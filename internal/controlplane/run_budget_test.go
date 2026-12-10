package controlplane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDurableEvolutionBudget(t *testing.T) {
	dsn := os.Getenv("EVOLVER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set EVOLVER_TEST_DATABASE_URL for PostgreSQL integration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	namespace := fmt.Sprintf("evolver_budget_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE")
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = namespace
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}

	t.Setenv("EVOLVER_RUN_MAX_SECONDS", "600")
	t.Setenv("EVOLVER_RUN_MAX_CANDIDATES", "2")
	t.Setenv("EVOLVER_RUN_MAX_SANDBOXES", "2")
	t.Setenv("EVOLVER_RUN_MAX_ARCHIVE_BYTES", "1048576")
	e := engine{db}
	t.Run("clock budget expires and archives without performing a task", func(t *testing.T) {
		id, err := e.start(ctx, "daily:2025-03-22")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, "UPDATE evolution_run SET budget_deadline=clock_timestamp()-interval '1 second' WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
		if progressed, err := e.step(ctx); err != nil || !progressed {
			t.Fatalf("budget expiry did not progress: %v %v", progressed, err)
		}
		report, err := e.readRunProgress(ctx, id, runProgressFilter{Limit: 10})
		if err != nil || report.Run.FailureReason == nil || *report.Run.FailureReason != "budget_deadline" ||
			report.Run.State != "failed" || len(report.Events) != 2 || report.Events[1].Event != "failed" {
			t.Fatalf("deadline failure not visible: %+v %v", report, err)
		}
		for _, task := range report.Tasks {
			if task.Attempts != 0 {
				t.Fatalf("expired run started %s", task.Name)
			}
		}
	})

	t.Run("candidate and sandbox reservations survive a worker replacement", func(t *testing.T) {
		id, err := e.start(ctx, "manual:budget-reservations")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, "INSERT INTO evolution_research_job(run_id,category) VALUES($1,'test')", id); err != nil {
			t.Fatal(err)
		}
		worker := automaticResearch{engine: e}
		first, err := worker.claim(ctx)
		if err != nil || first.RunID != id || first.MaxCandidates != 2 || first.Deadline.Sub(first.ClaimedAt) < 590*time.Second {
			t.Fatalf("first claim is missing the pinned budget: %+v %v", first, err)
		}
		plan := researchPlan{Alternatives: []sourceProposal{{ID: "one"}, {ID: "two"}}}
		if err := worker.reserveCandidatePlan(ctx, first, plan); err != nil {
			t.Fatal(err)
		}
		release, err := worker.reserveSandbox(ctx, first, 800<<10)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worker.reserveSandbox(ctx, first, 1); !errors.Is(err, errRunBudget) {
			t.Fatalf("same worker reserved two concurrent sandboxes: %v", err)
		}
		if _, err := db.Exec(ctx, "UPDATE evolution_research_job SET lease_until=now() WHERE id=$1", first.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := worker.claim(ctx); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("another worker overlapped the in-flight sandbox: %v", err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		second, err := worker.claim(ctx)
		if err != nil || second.ID != first.ID || second.Attempt != 2 {
			t.Fatalf("worker did not recover the bounded job: %+v %v", second, err)
		}
		if err := worker.reserveCandidatePlan(ctx, second, plan); err != nil {
			t.Fatalf("existing plan was charged twice: %v", err)
		}
		if err := worker.reserveCandidatePlan(ctx, second, researchPlan{Alternatives: []sourceProposal{{ID: "new"}}}); !errors.Is(err, errRunBudget) {
			t.Fatalf("different plan exceeded candidate budget: %v", err)
		}
		if _, err := worker.reserveSandbox(ctx, first, 1); !errors.Is(err, errRunBudget) {
			t.Fatalf("stale attempt reserved a sandbox: %v", err)
		}
		if _, err := worker.reserveSandbox(ctx, second, 225<<10); !errors.Is(err, errRunBudget) {
			t.Fatalf("archive byte ceiling was exceeded: %v", err)
		}
		release, err = worker.reserveSandbox(ctx, second, 200<<10)
		if err != nil {
			t.Fatal(err)
		}
		if err := release(); err != nil {
			t.Fatal(err)
		}
		if _, err := worker.reserveSandbox(ctx, second, 1); !errors.Is(err, errRunBudget) {
			t.Fatalf("third sandbox exceeded budget: %v", err)
		}
		report, err := e.readRunProgress(ctx, id, runProgressFilter{Limit: 10})
		if err != nil || report.Automatic == nil || report.Automatic.CandidateVersions != 2 ||
			report.Automatic.SandboxDispatches != 2 || report.Automatic.SandboxArchiveBytes != 1000<<10 ||
			report.Run.Budget.MaxParallel != 1 {
			t.Fatalf("persisted usage incorrect: %+v %v", report.Automatic, err)
		}
		if _, err := db.Exec(ctx, "UPDATE evolution_run SET budget_deadline=clock_timestamp()-interval '1 second' WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
		worker.runJob(ctx, second)
		var state, reason string
		if err := db.QueryRow(ctx, "SELECT state,error FROM evolution_research_job WHERE id=$1", second.ID).Scan(&state, &reason); err != nil ||
			state != "failed" || reason != "budget_deadline" {
			t.Fatalf("late worker result did not fail at the persisted deadline: state=%q reason=%q error=%v", state, reason, err)
		}
	})
	t.Run("research memory stores only checked experiments in the matching history", func(t *testing.T) {
		verifyDurableResearchMemory(t, ctx, db)
	})
}
