package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type automaticSettings struct {
	Trial        string `json:"trial_config"`
	Research     string `json:"research_config"`
	ArtifactRoot string `json:"artifact_root"`
}

type automaticResearch struct {
	engine
	settings automaticSettings
	trial    trialConfig
	research researchConfig
	token    string
}

type researchJob struct {
	ID       int64
	RunID    int64
	Attempt  int
	Category string
}

func newAutomaticResearch(e engine, filename string) (*automaticResearch, error) {
	if filename == "" {
		return nil, nil
	}
	worker := &automaticResearch{engine: e, token: os.Getenv("EVOLVER_RESEARCH_TOKEN")}
	if err := readJSONFile(filename, 64<<10, &worker.settings); err != nil {
		return nil, err
	}
	settings := worker.settings
	if !filepath.IsAbs(settings.ArtifactRoot) || !filepath.IsAbs(settings.Trial) || !filepath.IsAbs(settings.Research) {
		return nil, errors.New("automatic research paths must be absolute")
	}
	stat, err := os.Lstat(settings.ArtifactRoot)
	if err != nil {
		return nil, err
	}
	if !stat.IsDir() {
		return nil, errors.New("automatic research artifact root must be an existing directory")
	}
	if err := readJSONFile(settings.Trial, 64<<10, &worker.trial); err != nil {
		return nil, err
	}
	if err := worker.trial.validate(); err != nil {
		return nil, err
	}
	if err := readJSONFile(settings.Research, 64<<10, &worker.research); err != nil {
		return nil, err
	}
	if err := worker.research.validate(); err != nil {
		return nil, err
	}
	return worker, nil
}

func (a automaticResearch) claim(ctx context.Context) (researchJob, error) {
	var job researchJob
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO evolution_research_job(run_id, category)
            SELECT r.id, focus.category
            FROM evolution_run r JOIN evolution_task task ON task.run_id=r.id AND task.name='research'
            CROSS JOIN LATERAL (
                SELECT h->>'category' AS category FROM jsonb_array_elements(task.result) h
                ORDER BY jsonb_array_length(h->'evidence') DESC,h->>'category' LIMIT 1
            ) focus
            WHERE r.trigger_key LIKE 'daily:%' AND r.completed_at IS NOT NULL
              AND r.created_at>=now()-interval '24 hours'
            ON CONFLICT (run_id) DO NOTHING`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE evolution_research_job SET state='failed', error='worker lease expired twice', lease_until=NULL
            WHERE state='running' AND attempts>=2 AND lease_until<=now()`)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `WITH eligible AS (
            SELECT id FROM evolution_research_job WHERE state='pending' OR
                (state='running' AND attempts<2 AND lease_until<=now())
            ORDER BY id FOR UPDATE SKIP LOCKED LIMIT 1
        ) UPDATE evolution_research_job j SET state='running', attempts=attempts+1,
            lease_until=now()+interval '80 minutes'
          FROM eligible WHERE j.id=eligible.id RETURNING j.id,j.run_id,j.attempts,j.category`).
			Scan(&job.ID, &job.RunID, &job.Attempt, &job.Category)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err == nil && job.ID == 0 {
		err = pgx.ErrNoRows
	}
	return job, err
}

func (a automaticResearch) work(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, 5*time.Second)
		job, err := a.claim(call)
		cancel()
		if err == nil {
			a.runJob(ctx, job)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
			log.Printf("automatic research queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a automaticResearch) runJob(parent context.Context, job researchJob) {
	ctx, cancel := context.WithTimeout(parent, 70*time.Minute)
	defer cancel()
	progress := func(stage, event string) {
		call, done := context.WithTimeout(parent, 5*time.Second)
		defer done()
		if err := recordRunProgress(call, a.db, job.RunID, "automatic", stage, event, job.Attempt); err != nil && parent.Err() == nil {
			log.Printf("automatic research progress %d: %v", job.ID, err)
		}
	}
	objective := fmt.Sprintf("Investigate recurring %q failures from local evolution run %d. Propose and compare routine software reliability, test or performance improvements within the approved source files.", job.Category, job.RunID)
	progress("research_plan", "started")
	planCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
	plan, err := a.research.plan(planCtx, a.trial, objective, a.token)
	stop()
	root := filepath.Join(a.settings.ArtifactRoot, fmt.Sprintf("run-%d-attempt-%d", job.RunID, job.Attempt))
	var selected *string
	if err == nil {
		progress("research_plan", "completed")
		progress("experiment", "started")
		var report trialReport
		report, err = a.trial.runExperiment(ctx, plan, root)
		selected = report.Selected
		if err == nil {
			progress("experiment", "completed")
		} else if parent.Err() == nil {
			progress("experiment", "failed")
		}
	} else if parent.Err() == nil {
		progress("research_plan", "failed")
	}
	if parent.Err() != nil {
		return
	} // Lease expiry allows another worker to resume.
	save, stop := context.WithTimeout(parent, 5*time.Second)
	defer stop()
	phase, diagnostic := "completed", ""
	if err != nil {
		phase = "failed"
		diagnostic = "research or experiment failed; see control-plane log and retained evidence"
		log.Printf("automatic research job %d: %v", job.ID, err)
	}
	if _, err := a.db.Exec(save, `UPDATE evolution_research_job SET state=$3, lease_until=NULL, error=NULLIF($4,''),
        artifact_path=$5, selected=$6 WHERE id=$1 AND attempts=$2 AND state='running'`,
		job.ID, job.Attempt, phase, diagnostic, root, selected); err != nil {
		log.Printf("finish automatic research job %d: %v", job.ID, err)
	}
}

func (a automaticResearch) readJob(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", http.StatusBadRequest)
		return
	}
	var data []byte
	err = a.db.QueryRow(req.Context(), `SELECT to_jsonb(j) FROM evolution_research_job j WHERE run_id=$1`, id).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}
