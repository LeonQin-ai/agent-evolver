package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type runProgressExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// recordRunProgress stores only milestones whose names come from the worker or
// the compiled workflow. Results, paths, source, and diagnostics stay outside
// the progress stream.
func recordRunProgress(
	ctx context.Context,
	executor runProgressExecutor,
	runID int64,
	scope, stage, event string,
	attempt int,
) error {
	return recordRunProgressAt(ctx, executor, runID, scope, stage, event, attempt, nil)
}

func recordRunProgressAt(ctx context.Context, executor runProgressExecutor, runID int64,
	scope, stage, event string, attempt int, at *time.Time,
) error {
	var valid bool
	switch scope {
	case "task":
		for _, task := range workflow {
			if task.name == stage {
				valid = (event == "started" && attempt >= 0 && attempt <= 8) ||
					(event == "failed" && attempt > 0 && attempt <= 8)
				break
			}
		}
	case "automatic":
		valid = (stage == "research_plan" || stage == "experiment" || stage == "source_publication") && attempt > 0 &&
			(event == "started" || event == "completed" || event == "failed")
		retryStage := stage == "local_retry_release" || stage == "local_retry_review" || stage == "local_retry_rollback"
		workflowStage := stage == "workflow_release" || stage == "workflow_rollback"
		valid = valid || ((retryStage || workflowStage) && event == "completed" && attempt == 1)
	}
	if runID <= 0 || !valid {
		return errors.New("invalid evolution progress milestone")
	}
	_, err := executor.Exec(ctx, `SELECT record_evolution_progress_event_at($1,$2,$3,$4,NULLIF($5,0),$6)`,
		runID, scope, stage, event, attempt, at)
	return err
}

type runProgressRun struct {
	ID            int64             `json:"id"`
	Trigger       string            `json:"trigger"`
	DailyDate     string            `json:"daily_date,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	CompletedAt   *time.Time        `json:"completed_at,omitempty"`
	CancelledAt   *time.Time        `json:"cancelled_at,omitempty"`
	FailedAt      *time.Time        `json:"failed_at,omitempty"`
	FailureReason *string           `json:"failure_reason,omitempty"`
	Budget        runProgressBudget `json:"budget"`
	State         string            `json:"state"`
}

type runProgressBudget struct {
	Deadline        time.Time `json:"deadline"`
	MaxCandidates   int       `json:"max_candidates"`
	MaxSandboxes    int       `json:"max_sandboxes"`
	MaxArchiveBytes int64     `json:"max_archive_bytes"`
	MaxParallel     int       `json:"max_parallel_experiments"`
}

type runProgressTask struct {
	Name         string     `json:"name"`
	State        string     `json:"state"`
	Dependencies []string   `json:"dependencies"`
	Attempts     int        `json:"attempts"`
	MaxAttempts  int        `json:"max_attempts"`
	TimeoutMS    int        `json:"timeout_ms"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

type runProgressJob struct {
	State               string  `json:"state"`
	Attempts            int     `json:"attempts"`
	Selected            bool    `json:"selected"`
	BudgetFailure       *string `json:"budget_failure,omitempty"`
	CandidateVersions   int     `json:"candidate_versions"`
	SandboxDispatches   int     `json:"sandbox_dispatches"`
	SandboxArchiveBytes int64   `json:"sandbox_archive_bytes"`
}

type runProgressEvent struct {
	ID      int64     `json:"id"`
	Scope   string    `json:"scope"`
	Stage   string    `json:"stage"`
	Event   string    `json:"event"`
	At      time.Time `json:"at"`
	Attempt *int      `json:"attempt,omitempty"`
}

type runProgressReport struct {
	Run       runProgressRun     `json:"run"`
	Tasks     []runProgressTask  `json:"tasks"`
	Automatic *runProgressJob    `json:"automatic"`
	Events    []runProgressEvent `json:"events"`
	Cursor    int64              `json:"cursor"`
	HasMore   bool               `json:"has_more"`
}

type runProgressFilter struct {
	After int64
	Since *time.Time
	Limit int
}

func parseRunProgressFilter(rawQuery string) (runProgressFilter, error) {
	filter := runProgressFilter{Limit: 100}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return filter, errors.New("invalid progress query")
	}
	for key, items := range values {
		if len(items) != 1 {
			return filter, errors.New("repeated progress query parameter")
		}
		switch key {
		case "after":
			value, err := strconv.ParseInt(items[0], 10, 64)
			if err != nil || value < 0 {
				return filter, errors.New("after must be a nonnegative event cursor")
			}
			filter.After = value
		case "since":
			value, err := time.Parse(time.RFC3339, items[0])
			if err != nil {
				return filter, errors.New("since must be an RFC3339 timestamp")
			}
			filter.Since = &value
		case "limit":
			value, err := strconv.Atoi(items[0])
			if err != nil || value < 1 || value > 200 {
				return filter, errors.New("limit must be between 1 and 200")
			}
			filter.Limit = value
		default:
			return filter, errors.New("unknown progress query parameter")
		}
	}
	return filter, nil
}

func (e engine) readRunProgress(ctx context.Context, id int64, filter runProgressFilter) (runProgressReport, error) {
	report := runProgressReport{
		Tasks:  []runProgressTask{},
		Events: []runProgressEvent{},
		Cursor: filter.After,
	}
	tx, err := e.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return report, err
	}
	defer tx.Rollback(ctx)

	var triggerKey string
	run := &report.Run
	err = tx.QueryRow(ctx, `SELECT id,trigger_key,created_at,completed_at,cancelled_at,failed_at,failure_reason,
		budget_deadline,budget_max_candidates,budget_max_sandboxes,budget_max_archive_bytes
		FROM evolution_run WHERE id=$1`, id).
		Scan(&run.ID, &triggerKey, &run.CreatedAt, &run.CompletedAt, &run.CancelledAt, &run.FailedAt, &run.FailureReason,
			&run.Budget.Deadline, &run.Budget.MaxCandidates, &run.Budget.MaxSandboxes, &run.Budget.MaxArchiveBytes)
	if err != nil {
		return report, err
	}
	run.Budget.MaxParallel = 1
	trigger, detail, _ := strings.Cut(triggerKey, ":")
	switch trigger {
	case "daily":
		run.Trigger = "daily"
		if day, err := time.Parse(time.DateOnly, detail); err == nil {
			run.DailyDate = day.Format(time.DateOnly)
		}
	case "event", "manual":
		run.Trigger = trigger
	default:
		run.Trigger = "other"
	}
	switch {
	case run.CompletedAt != nil:
		run.State = "completed"
	case run.CancelledAt != nil:
		run.State = "cancelled"
	case run.FailedAt != nil:
		run.State = "failed"
	default:
		run.State = "pending"
	}
	rows, err := tx.Query(ctx, `SELECT t.name,t.state,t.dependencies,t.attempts,t.max_attempts,t.timeout_ms,
		(SELECT ev.occurred_at FROM evolution_progress_event ev
		 WHERE ev.run_id=t.run_id AND ev.scope='task' AND ev.stage=t.name AND ev.event='started'
		 ORDER BY ev.id DESC LIMIT 1),
		COALESCE((SELECT ev.occurred_at FROM evolution_progress_event ev
		 WHERE ev.run_id=t.run_id AND ev.scope='task' AND ev.stage=t.name AND ev.event='completed'
		 ORDER BY ev.id DESC LIMIT 1), t.completed_at)
		FROM evolution_task t WHERE t.run_id=$1 ORDER BY t.name`, id)
	if err != nil {
		return report, err
	}
	report.Tasks, err = pgx.CollectRows(rows, pgx.RowToStructByPos[runProgressTask])
	if err != nil {
		return report, err
	}
	var job runProgressJob
	err = tx.QueryRow(ctx, `SELECT state,attempts,selected IS NOT NULL,
		CASE WHEN error IN ('budget_deadline','budget_exhausted') THEN error END,
		candidate_versions,sandbox_dispatches,sandbox_archive_bytes FROM evolution_research_job WHERE run_id=$1`, id).
		Scan(&job.State, &job.Attempts, &job.Selected, &job.BudgetFailure,
			&job.CandidateVersions, &job.SandboxDispatches, &job.SandboxArchiveBytes)
	if err == nil {
		report.Automatic = &job
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return report, err
	}

	rows, err = tx.Query(ctx, `SELECT id, scope, stage, event, occurred_at, attempt
		FROM evolution_progress_event WHERE run_id=$1 AND id>$2 AND ($3::timestamptz IS NULL OR occurred_at >= $3)
		ORDER BY id LIMIT $4`, id, filter.After, filter.Since, filter.Limit+1)
	if err != nil {
		return report, err
	}
	events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[runProgressEvent])
	if err != nil {
		return report, err
	}
	if len(events) > filter.Limit {
		report.HasMore = true
		events = events[:filter.Limit]
	}
	if len(events) > 0 {
		report.Events = events
		report.Cursor = events[len(events)-1].ID
	}
	return report, tx.Commit(ctx)
}

func (e engine) runProgress(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", http.StatusBadRequest)
		return
	}
	filter, err := parseRunProgressFilter(req.URL.RawQuery)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	report, err := e.readRunProgress(req.Context(), id, filter)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		dbError(w, fmt.Errorf("run %d progress: %w", id, err))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, report)
}
