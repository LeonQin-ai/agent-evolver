package controlplane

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
	Trial         string `json:"trial_config"`
	Research      string `json:"research_config"`
	ArtifactRoot  string `json:"artifact_root"`
	ApprovalInbox string `json:"approval_inbox,omitempty"`
}

type automaticResearch struct {
	engine
	settings automaticSettings
	trial    trialConfig
	research researchConfig
	token    string
}

type researchJob struct {
	ID            int64
	RunID         int64
	Attempt       int
	Category      string
	Signal        *performanceSignal
	MaxCandidates int
	Deadline      time.Time
	ClaimedAt     time.Time
}

type performanceSignal struct {
	HistoricalP95MS int64 `json:"historical_p95_ms"`
	CurrentP95MS    int64 `json:"current_p95_ms"`
	HistoricalN     int   `json:"historical_samples"`
	CurrentN        int   `json:"current_samples"`
}

// Compare paired time windows within one runtime source. The plan receives
// only the sample counts and percentiles, not the source identity or tasks.
const enqueuePerformanceResearch = `INSERT INTO evolution_research_job(run_id,category,performance_signal)
	SELECT r.id,'performance_regression',to_jsonb(chosen)
	FROM evolution_run r CROSS JOIN LATERAL (
		WITH measured AS (
			SELECT metrics->>'source' AS source,(metrics->>'elapsed_ms')::bigint AS elapsed,
				(metrics->>'recorded_ms')::bigint>=(EXTRACT(EPOCH FROM (r.created_at-interval '1 day'))*1000)::bigint AS recent
			FROM evolution_trace WHERE metrics->>'stage'='task' AND metrics ? 'source'
			AND metrics ? 'elapsed_ms' AND metrics ? 'recorded_ms' AND received_at>=r.created_at-interval '8 days' AND received_at<=r.created_at
			AND (metrics->>'recorded_ms')::bigint BETWEEN (EXTRACT(EPOCH FROM (r.created_at-interval '8 days'))*1000)::bigint
			AND (EXTRACT(EPOCH FROM r.created_at)*1000)::bigint
		), grouped AS (
			SELECT source,count(*) FILTER(WHERE recent) AS current_samples,
				count(*) FILTER(WHERE NOT recent) AS historical_samples,
				percentile_disc(0.95) WITHIN GROUP(ORDER BY elapsed) FILTER(WHERE recent) AS current_p95_ms,
				percentile_disc(0.95) WITHIN GROUP(ORDER BY elapsed) FILTER(WHERE NOT recent) AS historical_p95_ms
			FROM measured GROUP BY source
		)
		SELECT current_samples,historical_samples,current_p95_ms,historical_p95_ms FROM grouped
		WHERE current_samples>=20 AND historical_samples>=20 AND historical_p95_ms>0
		AND current_p95_ms*100>=historical_p95_ms*125 AND current_p95_ms>=historical_p95_ms+50
		ORDER BY current_p95_ms-historical_p95_ms DESC,source LIMIT 1
	) chosen
	WHERE r.trigger_key LIKE 'daily:%' AND r.completed_at IS NOT NULL AND r.created_at>=now()-interval '24 hours'
	AND r.budget_deadline>clock_timestamp()
	AND NOT EXISTS (SELECT 1 FROM evolution_research_job j WHERE j.run_id=r.id)
	ON CONFLICT(run_id) DO NOTHING`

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
	if settings.ApprovalInbox != "" {
		if err := checkApprovalInbox(settings.ApprovalInbox); err != nil {
			return nil, err
		}
		registry, err := newSourceRegistry(true)
		if err != nil {
			return nil, err
		}
		if _, err := evaluationPublicKey(registry); err != nil {
			return nil, err
		}
	}
	return worker, nil
}

func (a automaticResearch) claim(ctx context.Context) (researchJob, error) {
	var job researchJob
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, enqueuePerformanceResearch); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO evolution_research_job(run_id, category)
            SELECT r.id, focus.category
            FROM evolution_run r JOIN evolution_task task ON task.run_id=r.id AND task.name='research'
            CROSS JOIN LATERAL (
                SELECT h->>'category' AS category FROM jsonb_array_elements(task.result) h
                ORDER BY jsonb_array_length(h->'evidence') DESC,h->>'category' LIMIT 1
            ) focus
            WHERE r.trigger_key LIKE 'daily:%' AND r.completed_at IS NOT NULL
              AND r.created_at>=now()-interval '24 hours'
              AND r.budget_deadline>clock_timestamp()
            ON CONFLICT (run_id) DO NOTHING`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `WITH expired AS (
			SELECT j.id,CASE WHEN r.budget_deadline<=clock_timestamp() THEN 'budget_deadline' ELSE 'worker lease expired twice' END AS reason
			FROM evolution_research_job j JOIN evolution_run r ON r.id=j.run_id
			WHERE j.state IN ('pending','running') AND (r.budget_deadline<=clock_timestamp() OR
				(j.state='running' AND j.attempts>=2 AND j.lease_until<=clock_timestamp()))
			ORDER BY j.id LIMIT 20 FOR NO KEY UPDATE OF j SKIP LOCKED
		) UPDATE evolution_research_job j SET state='failed',error=expired.reason,lease_until=NULL
		FROM expired WHERE j.id=expired.id`)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `WITH eligible AS (
			SELECT j.id,r.budget_max_candidates,r.budget_deadline
			FROM evolution_research_job j JOIN evolution_run r ON r.id=j.run_id
			WHERE r.budget_deadline>clock_timestamp() AND
				(j.state='pending' OR (j.state='running' AND j.attempts<2 AND j.lease_until<=clock_timestamp()
					AND (j.sandbox_reserved_until IS NULL OR j.sandbox_reserved_until<=clock_timestamp())))
			ORDER BY j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED
		) UPDATE evolution_research_job j SET state='running',attempts=attempts+1,
			lease_until=LEAST(clock_timestamp()+interval '80 minutes',eligible.budget_deadline)
		FROM eligible WHERE j.id=eligible.id
		RETURNING j.id,j.run_id,j.attempts,j.category,j.performance_signal,
			eligible.budget_max_candidates,eligible.budget_deadline,clock_timestamp()`).
			Scan(&job.ID, &job.RunID, &job.Attempt, &job.Category, &job.Signal, &job.MaxCandidates, &job.Deadline, &job.ClaimedAt)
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
	if a.settings.ApprovalInbox != "" {
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.workSourcePublications(ctx)
		}()
		defer func() { <-done }()
	}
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
	ctx, cancel := context.WithTimeout(parent, min(70*time.Minute, job.Deadline.Sub(job.ClaimedAt)))
	defer cancel()
	progress := func(stage, event string) {
		call, done := context.WithTimeout(parent, 5*time.Second)
		defer done()
		if err := recordRunProgress(call, a.db, job.RunID, "automatic", stage, event, job.Attempt); err != nil && parent.Err() == nil {
			log.Printf("automatic research progress %d: %v", job.ID, err)
		}
	}
	objective := fmt.Sprintf("Investigate recurring %q failures from local evolution run %d. Propose and compare routine software reliability, test or performance improvements within the approved source files.", job.Category, job.RunID)
	if s := job.Signal; s != nil {
		objective = fmt.Sprintf("Investigate the measured p95 runtime latency change in local evolution run %d: %d ms across %d recent tasks versus %d ms across %d earlier tasks from the same runtime. Use the approved source files to propose bounded performance alternatives and validate them against the independent suite.",
			job.RunID, s.CurrentP95MS, s.CurrentN, s.HistoricalP95MS, s.HistoricalN)
	}
	progress("research_plan", "started")
	var plan researchPlan
	var root string
	var resume bool
	scope, err := a.memoryScope()
	if err == nil {
		plan, root, resume, err = a.planJob(ctx, job, objective, scope)
	}
	if err == nil {
		err = a.reserveCandidatePlan(ctx, job, plan)
	}
	var selected *string
	var finding *researchFinding
	if err == nil {
		progress("research_plan", "completed")
		progress("experiment", "started")
		var report trialReport
		experimentCtx := withSandboxBudget(ctx, func(call context.Context, bytes int64) (func() error, error) {
			return a.reserveSandbox(call, job, bytes)
		})
		report, err = a.trial.runCheckpointedExperiment(experimentCtx, plan, root, resume)
		finding = report.measuredFinding
		if err == nil && a.research.Architecture {
			err = recordArchitectureDecision(root, plan, report)
		}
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
	if errors.Is(err, errRunBudget) {
		diagnostic = "budget_exhausted"
	}
	if err := a.finishJob(save, job, phase, diagnostic, root, selected, scope, finding); err != nil {
		log.Printf("finish automatic research job %d: %v", job.ID, err)
	}
}

func (a automaticResearch) finishJob(ctx context.Context, job researchJob, phase, diagnostic, root string,
	selected *string, scope string, finding *researchFinding,
) error {
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var state string
		err := tx.QueryRow(ctx, `UPDATE evolution_research_job j SET
			state=CASE WHEN r.budget_deadline<=statement_timestamp() THEN 'failed' ELSE $3 END,lease_until=NULL,
			error=CASE WHEN r.budget_deadline<=statement_timestamp() THEN 'budget_deadline' ELSE NULLIF($4,'') END,
			artifact_path=$5,selected=CASE WHEN r.budget_deadline>statement_timestamp() AND $3='completed' THEN $6 END
			FROM evolution_run r WHERE j.id=$1 AND j.attempts=$2 AND j.state='running' AND r.id=j.run_id
			RETURNING j.state`, job.ID, job.Attempt, phase, diagnostic, root, selected).Scan(&state)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || state != "completed" || finding == nil {
			return err
		}
		data, err := json.Marshal(finding)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO evolution_research_memory(run_id,scope_sha256,evaluation_sha256,finding)
			VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, job.RunID, scope, finding.EvaluationSHA256, data)
		return err
	})
}

func (a automaticResearch) planJob(ctx context.Context, job researchJob, objective, scope string) (researchPlan, string, bool, error) {
	root := filepath.Join(a.settings.ArtifactRoot, fmt.Sprintf("run-%d-attempt-%d", job.RunID, job.Attempt))
	if job.Attempt > 1 {
		previous := filepath.Join(a.settings.ArtifactRoot, fmt.Sprintf("run-%d-attempt-%d", job.RunID, job.Attempt-1))
		_, err := os.Lstat(filepath.Join(previous, "checkpoints", checkpointFilename(1)))
		if err == nil {
			var plan researchPlan
			if err := readJSONFile(filepath.Join(previous, "plan.json"), 16<<20, &plan); err != nil {
				return plan, previous, false, err
			}
			if plan.Objective != objective {
				return plan, previous, false, errors.New("checkpoint objective does not match the research job")
			}
			return plan, previous, true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return researchPlan{}, previous, false, err
		}
	}
	planCtx, stop := context.WithTimeout(ctx, 2*time.Minute)
	defer stop()
	planner := a.research
	planner.candidateLimit = job.MaxCandidates
	findings, err := a.priorResearchFindings(planCtx, job.RunID, scope)
	if err != nil {
		return researchPlan{}, root, false, err
	}
	planner.priorFindings = findings
	plan, err := planner.plan(planCtx, a.trial, objective, a.token)
	return plan, root, false, err
}

func (a automaticResearch) readJob(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", http.StatusBadRequest)
		return
	}
	var data []byte
	err = a.db.QueryRow(req.Context(), `SELECT to_jsonb(j) || jsonb_build_object('source_publication',
		CASE WHEN p.run_id IS NOT NULL THEN jsonb_build_object('attempts',p.attempts,'candidate_release',p.candidate_release,
			'github_dispatched',p.github_dispatched,'completed_at',p.completed_at,'next_attempt',p.next_attempt,
			'last_error',p.last_error) END)
		FROM evolution_research_job j LEFT JOIN evolution_research_publication p ON p.run_id=j.run_id
		WHERE j.run_id=$1`, id).Scan(&data)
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
