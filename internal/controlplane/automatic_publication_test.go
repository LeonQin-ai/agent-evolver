package controlplane

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func verifyAutomaticSourcePublication(t *testing.T, config trialConfig, experiment string,
	release, evaluator ed25519.PrivateKey, approval []byte) {
	t.Helper()
	dsn := os.Getenv("EVOLVER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set EVOLVER_TEST_DATABASE_URL for PostgreSQL integration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	namespace := fmt.Sprintf("source_publication_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE")
	pool, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	pool.ConnConfig.RuntimeParams["search_path"] = namespace
	db, err := pgxpool.NewWithConfig(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	a := automaticResearch{engine: engine{db}, trial: config,
		settings: automaticSettings{ApprovalInbox: t.TempDir(), ArtifactRoot: filepath.Dir(experiment)}}
	t.Setenv("EVOLVER_CODE_RELEASE_DIR", t.TempDir())
	// A malformed explicit destination exercises the retained-candidate failure
	// path without using the network or borrowing an operator credential.
	t.Setenv(githubReleaseRepositoryEnv, "invalid-repository")
	t.Setenv(githubReleaseTokenEnv, "")
	startJob := func(trigger string, selected *string) int64 {
		t.Helper()
		run, err := a.start(ctx, trigger)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, "UPDATE evolution_run SET completed_at=now() WHERE id=$1", run); err != nil {
			t.Fatal(err)
		}
		directory := filepath.Join(a.settings.ArtifactRoot, fmt.Sprintf("run-%d-attempt-1", run))
		if _, err := db.Exec(ctx, `INSERT INTO evolution_research_job(run_id,category,state,attempts,artifact_path,selected)
			VALUES($1,'tool','completed',1,$2,$3)`, run, directory, selected); err != nil {
			t.Fatal(err)
		}
		return run
	}
	selected := "example"
	run := startJob("daily:2026-01-01", &selected)
	manual := startJob("manual:never-publish", &selected)
	unchosen := startJob("daily:2026-01-02", nil)
	actual := filepath.Join(a.settings.ArtifactRoot, fmt.Sprintf("run-%d-attempt-1", run))
	if err := os.Rename(experiment, actual); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Rename(actual, experiment); err != nil {
			t.Error(err)
		}
	})
	signatureFile := func(id int64) string {
		return filepath.Join(a.settings.ApprovalInbox, fmt.Sprintf("run-%d.sig", id))
	}
	deposit := func(id int64, key ed25519.PrivateKey) {
		t.Helper()
		signed := base64.StdEncoding.EncodeToString(ed25519.Sign(key, approval))
		if err := os.WriteFile(signatureFile(id), []byte(signed), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func() {
		t.Helper()
		if err := a.reconcileSourcePublications(ctx); err != nil {
			t.Fatal(err)
		}
	}
	deposit(manual, evaluator)
	deposit(unchosen, evaluator)
	reconcile()
	var count int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM evolution_research_publication").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unsigned or ineligible research entered publication: %d, %v", count, err)
	}
	deposit(run, release)
	job, err := a.claimSourcePublication(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.claimSourcePublication(ctx, run); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second worker claimed a leased run: %v", err)
	}
	inbox, err := os.OpenRoot(a.settings.ApprovalInbox)
	if err != nil {
		t.Fatal(err)
	}
	a.runSourcePublication(ctx, inbox, job)
	inbox.Close()
	state := func(wantAttempts int, wantComplete bool, wantReason string) *string {
		t.Helper()
		var attempts int
		var completed, dispatched bool
		var reason string
		var id *string
		err := db.QueryRow(ctx, `SELECT attempts,completed_at IS NOT NULL,github_dispatched,COALESCE(last_error,''),candidate_release
			FROM evolution_research_publication WHERE run_id=$1`, run).Scan(&attempts, &completed, &dispatched, &reason, &id)
		if err != nil || attempts != wantAttempts || completed != wantComplete || reason != wantReason || dispatched {
			t.Fatalf("publication state attempts=%d completed=%t dispatched=%t reason=%s err=%v", attempts, completed, dispatched, reason, err)
		}
		return id
	}
	if id := state(1, false, "approval_or_source"); id != nil {
		t.Fatal("release signer impersonated independent approver")
	}
	makeReady := func() {
		t.Helper()
		if _, err := db.Exec(ctx, "UPDATE evolution_research_publication SET next_attempt='epoch' WHERE run_id=$1", run); err != nil {
			t.Fatal(err)
		}
	}
	deposit(run, evaluator)
	reconcile()
	state(1, false, "approval_or_source")
	makeReady()
	reconcile()
	id := state(2, false, "github_dispatch")
	if id == nil || !sha256ID.MatchString(*id) {
		t.Fatal("candidate ID was not pinned before dispatch")
	}
	if err := os.Remove(signatureFile(run)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(githubReleaseRepositoryEnv, "")
	makeReady()
	reconcile()
	reconcile()
	final := state(3, true, "")
	if final == nil || *final != *id {
		t.Fatal("retry lost the previously signed candidate")
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/v1/runs/%d/research-job", run), nil)
	req.SetPathValue("id", fmt.Sprint(run))
	a.readJob(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"source_publication"`) || !strings.Contains(w.Body.String(), *id) {
		t.Fatalf("research audit missing source publication: %s", w.Body)
	}
	if err := db.QueryRow(ctx, `SELECT count(*) FROM evolution_progress_event
		WHERE run_id=$1 AND stage='source_publication' AND event='completed'`, run).Scan(&count); err != nil || count != 1 {
		t.Fatalf("publication finished without one milestone: %d, %v", count, err)
	}
}
