package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type sourcePublicationJob struct {
	RunID            int64
	Attempt          int
	ResearchAttempts int
	ArtifactPath     string
	Selected         string
	Pinned           *string
}

func checkApprovalInbox(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("automatic research approval_inbox must be an absolute path")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return errors.New("automatic research approval_inbox must be an existing directory")
	}
	return nil
}

func inboxSignatures(inbox *os.Root) ([]int64, error) {
	entries, err := fs.ReadDir(inbox.FS(), ".")
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, "run-") && strings.HasSuffix(name, ".sig") {
			value := name[4 : len(name)-4]
			if id, err := strconv.ParseInt(value, 10, 64); err == nil && id > 0 && strconv.FormatInt(id, 10) == value {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

func inboxSignature(inbox *os.Root, id int64) ([]byte, error) {
	name := fmt.Sprintf("run-%d.sig", id)
	original, err := inbox.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !original.Mode().IsRegular() || original.Size() < 1 || original.Size() > 512 {
		return nil, errors.New("detached approval must be a small regular file")
	}
	file, err := inbox.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(original, current) {
		return nil, errors.New("approval changed while opening")
	}
	signed, err := io.ReadAll(io.LimitReader(file, 513))
	if err != nil || len(signed) == 0 || len(signed) > 512 {
		return nil, errors.New("could not read detached approval")
	}
	return signed, nil
}

func (a automaticResearch) workSourcePublications(ctx context.Context) {
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		if err := a.reconcileSourcePublications(ctx); err != nil && ctx.Err() == nil {
			log.Printf("automatic source publication queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

const eligibleSourcePublication = `j.state='completed' AND j.selected IS NOT NULL AND j.artifact_path IS NOT NULL
	AND r.trigger_key LIKE 'daily:%' AND r.completed_at IS NOT NULL AND r.failed_at IS NULL AND r.cancelled_at IS NULL`

func (a automaticResearch) reconcileSourcePublications(ctx context.Context) error {
	inbox, err := os.OpenRoot(a.settings.ApprovalInbox)
	if err != nil {
		return err
	}
	defer inbox.Close()
	ids, err := inboxSignatures(inbox)
	if err != nil {
		return err
	}
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	rows, err := a.db.Query(call, `SELECT j.run_id FROM evolution_research_job j
		JOIN evolution_run r ON r.id=j.run_id
		LEFT JOIN evolution_research_publication p ON p.run_id=j.run_id
		WHERE `+eligibleSourcePublication+` AND (j.run_id=ANY($1) OR p.candidate_release IS NOT NULL)
		AND (p.run_id IS NULL OR (p.completed_at IS NULL AND p.next_attempt<=statement_timestamp()
			AND (p.lease_until IS NULL OR p.lease_until<=statement_timestamp())))
		ORDER BY j.run_id LIMIT 8`, ids)
	if err != nil {
		cancel()
		return err
	}
	ready, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	cancel()
	if err != nil {
		return err
	}
	for _, id := range ready {
		if err := ctx.Err(); err != nil {
			return err
		}
		call, cancel := context.WithTimeout(ctx, 5*time.Second)
		job, err := a.claimSourcePublication(call, id)
		cancel()
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		a.runSourcePublication(ctx, inbox, job)
	}
	return nil
}

func (a automaticResearch) claimSourcePublication(ctx context.Context, id int64) (sourcePublicationJob, error) {
	var job sourcePublicationJob
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `WITH eligible AS (
			SELECT j.run_id,j.attempts,j.artifact_path,j.selected FROM evolution_research_job j
			JOIN evolution_run r ON r.id=j.run_id WHERE j.run_id=$1 AND `+eligibleSourcePublication+`
		), leased AS (
			INSERT INTO evolution_research_publication AS p(run_id,attempts,lease_until,next_attempt)
			SELECT run_id,1,statement_timestamp()+interval '3 minutes',statement_timestamp() FROM eligible
			ON CONFLICT(run_id) DO UPDATE SET attempts=p.attempts+1,lease_until=EXCLUDED.lease_until
			WHERE p.completed_at IS NULL AND p.next_attempt<=statement_timestamp()
			AND (p.lease_until IS NULL OR p.lease_until<=statement_timestamp())
			RETURNING run_id,attempts,candidate_release
		) SELECT l.run_id,l.attempts,e.attempts,e.artifact_path,e.selected,l.candidate_release
		FROM leased l JOIN eligible e USING(run_id)`, id).
			Scan(&job.RunID, &job.Attempt, &job.ResearchAttempts, &job.ArtifactPath, &job.Selected, &job.Pinned)
		if err != nil {
			return err
		}
		return recordRunProgress(ctx, tx, id, "automatic", "source_publication", "started", job.Attempt)
	})
	return job, err
}

func (a automaticResearch) runSourcePublication(parent context.Context, inbox *os.Root, job sourcePublicationJob) {
	call, cancel := context.WithTimeout(parent, 2*time.Minute)
	dispatched, reason := a.publishSourceJob(call, inbox, job)
	cancel()
	if parent.Err() != nil {
		return
	}
	save, done := context.WithTimeout(parent, 5*time.Second)
	defer done()
	if err := a.finishSourcePublication(save, job, dispatched, reason); err != nil {
		log.Printf("record source publication for run %d: %v", job.RunID, err)
	} else if reason != "" {
		log.Printf("source publication for run %d is pending after %s", job.RunID, reason)
	}
}

func (a automaticResearch) publishSourceJob(ctx context.Context, inbox *os.Root, job sourcePublicationJob) (bool, string) {
	const sourceFailure = "approval_or_source"
	candidate := ""
	if job.Pinned != nil {
		candidate = *job.Pinned
		registry, err := newSourceRegistry(true)
		if err != nil || registry.verify(ctx, candidate) != nil {
			return false, sourceFailure
		}
	} else {
		// Only use the artifact directory owned by this research job, including
		// the previous attempt when checkpoint recovery reused it.
		found := false
		for attempt := 1; attempt <= job.ResearchAttempts && attempt <= 2; attempt++ {
			original := filepath.Join(a.settings.ArtifactRoot, fmt.Sprintf("run-%d-attempt-%d", job.RunID, attempt))
			if filepath.Clean(job.ArtifactPath) == original {
				found = true
				break
			}
		}
		if !found || !identifier.MatchString(job.Selected) {
			return false, sourceFailure
		}
		info, err := os.Lstat(job.ArtifactPath)
		if err != nil || !info.IsDir() {
			return false, sourceFailure
		}
		signature, err := inboxSignature(inbox, job.RunID)
		if err != nil {
			return false, sourceFailure
		}
		releases, err := publishExperiment(ctx, a.trial, job.ArtifactPath, signature, job.Selected)
		if err != nil {
			return false, sourceFailure
		}
		candidate = releases.Candidate
		// Pin the content ID before sending. A retry after an uncertain network
		// outcome always sends the same ID and targets the same GitHub tag.
		tag, err := a.db.Exec(ctx, `UPDATE evolution_research_publication SET candidate_release=$3
			WHERE run_id=$1 AND attempts=$2 AND completed_at IS NULL AND candidate_release IS NULL
			AND lease_until>statement_timestamp()`, job.RunID, job.Attempt, candidate)
		if err != nil || tag.RowsAffected() != 1 {
			return false, sourceFailure
		}
	}
	dispatched, err := dispatchPublishedCandidate(ctx, candidate)
	if err != nil {
		return false, "github_dispatch"
	}
	return dispatched, ""
}

func (a automaticResearch) finishSourcePublication(ctx context.Context, job sourcePublicationJob, dispatched bool, reason string) error {
	delay := 30 << min(job.Attempt-1, 6)
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE evolution_research_publication SET lease_until=NULL,
			next_attempt=CASE WHEN $3='' THEN NULL ELSE statement_timestamp()+($4::integer * interval '1 second') END,
			completed_at=CASE WHEN $3='' THEN statement_timestamp() END,
			last_error=NULLIF($3,''),github_dispatched=$5
			WHERE run_id=$1 AND attempts=$2 AND completed_at IS NULL
			AND ($3<>'' OR candidate_release IS NOT NULL) AND lease_until>statement_timestamp()`,
			job.RunID, job.Attempt, reason, delay, dispatched)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		event := "completed"
		if reason != "" {
			event = "failed"
		}
		return recordRunProgress(ctx, tx, job.RunID, "automatic", "source_publication", event, job.Attempt)
	})
}
