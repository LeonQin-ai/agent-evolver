package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

type runBudget struct {
	seconds, candidates, sandboxes int64
	archiveBytes                   int64
}

func readRunBudget() (runBudget, error) {
	budget := runBudget{seconds: 4 * 60 * 60, candidates: 3, sandboxes: 8, archiveBytes: 8 * maxArchiveBytes}
	limits := []struct {
		name     string
		value    *int64
		min, max int64
	}{
		{"EVOLVER_RUN_MAX_SECONDS", &budget.seconds, 5, 24 * 60 * 60},
		{"EVOLVER_RUN_MAX_CANDIDATES", &budget.candidates, 1, 3},
		{"EVOLVER_RUN_MAX_SANDBOXES", &budget.sandboxes, 1, 8},
		{"EVOLVER_RUN_MAX_ARCHIVE_BYTES", &budget.archiveBytes, 1 << 20, 8 * maxArchiveBytes},
	}
	for _, limit := range limits {
		if input := os.Getenv(limit.name); input != "" {
			value, err := strconv.ParseInt(input, 10, 64)
			if err != nil || value < limit.min || value > limit.max {
				return runBudget{}, fmt.Errorf("%s must be an integer between %d and %d", limit.name, limit.min, limit.max)
			}
			*limit.value = value
		}
	}
	return budget, nil
}

const expireRunBudget = `WITH expired AS (
	SELECT id FROM evolution_run WHERE budget_deadline <= clock_timestamp()
	AND completed_at IS NULL AND cancelled_at IS NULL AND failed_at IS NULL
	ORDER BY budget_deadline,id LIMIT 1 FOR NO KEY UPDATE SKIP LOCKED
) UPDATE evolution_run r SET failed_at=clock_timestamp(),failure_reason='budget_deadline'
FROM expired WHERE r.id=expired.id`

var errRunBudget = errors.New("evolution run budget exhausted or research attempt no longer active")

func (a automaticResearch) reserveCandidatePlan(ctx context.Context, job researchJob, plan researchPlan) error {
	if len(plan.Alternatives) < 1 || len(plan.Alternatives) > job.MaxCandidates {
		return errRunBudget
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	reservation, err := a.db.Exec(ctx, `UPDATE evolution_research_job j SET
		candidate_versions=candidate_versions+CASE WHEN plan_sha256 IS DISTINCT FROM $3 THEN $4::smallint ELSE 0 END,
		plan_sha256=$3 FROM evolution_run r WHERE j.id=$1 AND j.attempts=$2 AND r.id=j.run_id
		AND j.state='running' AND j.lease_until>clock_timestamp() AND r.budget_deadline>clock_timestamp()
		AND j.candidate_versions+CASE WHEN j.plan_sha256 IS DISTINCT FROM $3 THEN $4::smallint ELSE 0 END<=r.budget_max_candidates`,
		job.ID, job.Attempt, sourceDigest(data), len(plan.Alternatives))
	return checkBudgetReservation(reservation.RowsAffected(), err)
}

// Charge on dispatch, including any result lost before checkpointing. A
// replacement worker cannot overlap an outstanding call from an expired lease.
func (a automaticResearch) reserveSandbox(ctx context.Context, job researchJob, bytes int64) (func() error, error) {
	if bytes <= 0 || bytes > maxArchiveBytes {
		return nil, errRunBudget
	}
	reservation, err := a.db.Exec(ctx, `UPDATE evolution_research_job j SET
		sandbox_dispatches=sandbox_dispatches+1,sandbox_archive_bytes=sandbox_archive_bytes+$3,
		sandbox_reserved_until=clock_timestamp()+make_interval(secs=>$4)
		FROM evolution_run r WHERE j.id=$1 AND j.attempts=$2 AND r.id=j.run_id
		AND j.state='running' AND j.lease_until>clock_timestamp() AND r.budget_deadline>clock_timestamp()
		AND (j.sandbox_reserved_until IS NULL OR j.sandbox_reserved_until<=clock_timestamp())
		AND j.sandbox_dispatches<r.budget_max_sandboxes AND j.sandbox_archive_bytes+$3<=r.budget_max_archive_bytes`,
		job.ID, job.Attempt, bytes, sandboxCallTimeout.Seconds())
	if err := checkBudgetReservation(reservation.RowsAffected(), err); err != nil {
		return nil, err
	}
	return func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		released, err := a.db.Exec(cleanup, `UPDATE evolution_research_job j SET sandbox_reserved_until=NULL
			FROM evolution_run r WHERE j.id=$1 AND j.attempts=$2 AND j.state='running' AND r.id=j.run_id
			AND j.sandbox_reserved_until>clock_timestamp() AND r.budget_deadline>clock_timestamp()`, job.ID, job.Attempt)
		return checkBudgetReservation(released.RowsAffected(), err)
	}, nil
}

func checkBudgetReservation(rows int64, err error) error {
	if err == nil && rows != 1 {
		return errRunBudget
	}
	return err
}

type sandboxReservation func(context.Context, int64) (release func() error, err error)

type sandboxBudgetKey struct{}

func withSandboxBudget(ctx context.Context, reserve sandboxReservation) context.Context {
	return context.WithValue(ctx, sandboxBudgetKey{}, reserve)
}

func sandboxBudget(ctx context.Context, archive string) (func() error, error) {
	reserve, ok := ctx.Value(sandboxBudgetKey{}).(sandboxReservation)
	if !ok {
		return func() error { return nil }, nil
	}
	info, err := os.Stat(archive)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errRunBudget
	}
	return reserve(ctx, info.Size())
}
