package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLearnedWorkflowLimits(t *testing.T) {
	for _, scenario := range []struct {
		steps []learnedStep
		input string
	}{
		{[]learnedStep{{Operation: "shell"}}, "hello"},
		{[]learnedStep{{Operation: "trim", Argument: "unexpected"}}, "hello"},
		{[]learnedStep{{Operation: "trim"}, {Operation: "slug"}, {Operation: "uppercase"}}, "hello"},
		{[]learnedStep{{Operation: "json_field", Argument: "value"}}, `{"value":null}`},
		{[]learnedStep{{Operation: "json_field", Argument: "value"}}, `{"value":7}`},
		{[]learnedStep{{Operation: "csv_column", Argument: "2"}}, "a,b"},
		{[]learnedStep{{Operation: "csv_column", Argument: "0"}}, "a,b\nc,d"},
		{[]learnedStep{{Operation: "trim"}}, strings.Repeat("界", 400)},
	} {
		if _, err := runLearnedWorkflow(scenario.steps, scenario.input); err == nil {
			t.Errorf("unexpectedly accepted steps %+v and input %q", scenario.steps, scenario.input)
		}
	}
}

func TestLearnedWorkflowDailyRelease(t *testing.T) {
	dsn := os.Getenv("EVOLVER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set EVOLVER_TEST_DATABASE_URL for PostgreSQL integration")
	}
	ctx, stop := context.WithTimeout(context.Background(), 45*time.Second)
	defer stop()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	namespace := fmt.Sprintf("evolver_workflow_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = namespace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := learnedWorkflowRegistry{engine{pool}, key}
	operator, training, holdout := strings.Repeat("o", 32), strings.Repeat("t", 32), strings.Repeat("h", 32)
	if err := workflowTokens(key, operator, training, holdout); err != nil {
		t.Fatal(err)
	}
	if workflowTokens(key, operator, training, operator) == nil {
		t.Fatal("production allowed a shared validation/operator token")
	}
	router := registry.routes(key, operator, func(mux *http.ServeMux) { registry.register(mux, operator, training, holdout) })
	call := func(method, path, token, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		result := httptest.NewRecorder()
		router.ServeHTTP(result, req)
		if result.Code != status {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, result.Code, status, result.Body)
		}
		return result.Body.String()
	}
	sample := func(name, split, token, id, input, expected string, status int) {
		t.Helper()
		body, err := json.Marshal(map[string]string{"id": id, "input": input, "expected": expected})
		if err != nil {
			t.Fatal(err)
		}
		call("POST", "/v1/evidence/workflows/"+name+"/"+split, token, string(body), status)
	}
	type workflowOverviewRow struct {
		Name   string `json:"name"`
		Active bool   `json:"active"`
		Frozen bool   `json:"frozen"`
		Event  struct {
			Action string `json:"action"`
		} `json:"event"`
		Review struct {
			RunID      int64 `json:"run_id"`
			Holdout    int   `json:"holdout_count"`
			Baseline   int   `json:"baseline_matches"`
			Challenger int   `json:"challenger_matches"`
		} `json:"review"`
	}
	overview := func() map[string]workflowOverviewRow {
		t.Helper()
		body := call("GET", "/v1/evolution/overview", "", "", 200)
		var result struct {
			Profiles []workflowOverviewRow `json:"learned_workflows"`
		}
		if err := json.Unmarshal([]byte(body), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Profiles) > 6 || strings.Contains(body, "PRIVATE TRAIN") || strings.Contains(body, "Audit Label") ||
			strings.Contains(body, "evidence_sequences") || strings.Contains(body, "skill_markdown") {
			t.Fatalf("unbounded or private workflow overview: %s", body)
		}
		profiles := make(map[string]workflowOverviewRow, len(result.Profiles))
		for _, item := range result.Profiles {
			profiles[item.Name] = item
		}
		return profiles
	}
	const normalize = "normalize-label"
	const extract = "extract-column"
	const reject = "rejected-candidate"
	const execute = "/v1/workflows/execute"
	call("PUT", "/v1/workflows/"+normalize, training, `{"confirm":true}`, 401)
	for _, profile := range []string{normalize, extract, reject} {
		call("PUT", "/v1/workflows/"+profile, operator, `{"confirm":true}`, 200)
	}
	call("POST", execute, "", `{"name":"normalize-label","input":"  BEFORE "}`, 404)
	for i := range 4 {
		train := fmt.Sprintf("  PRIVATE TRAIN %d  ", i)
		validation := fmt.Sprintf("  Audit Label %d  ", i)
		id := fmt.Sprint(i)
		for _, profile := range []string{normalize, reject} {
			sample(profile, "training", training, "train-"+id, train, strings.ToLower(strings.TrimSpace(train)), 201)
			expected := strings.ToLower(strings.TrimSpace(validation))
			if profile == reject && i == 3 {
				expected = "a different verified result"
			}
			sample(profile, "holdout", holdout, "audit-"+id, validation, expected, 201)
		}
		sample(extract, "training", training, "train-"+id, fmt.Sprintf("x%d,code-%d, z%d", i, i, i), "code-"+id, 201)
		sample(extract, "holdout", holdout, "audit-"+id, fmt.Sprintf("p%d,trial-%d, q%d", i, i, i), "trial-"+id, 201)
	}
	sample(normalize, "training", training, "train-0", "  PRIVATE TRAIN 0  ", "private train 0", 200)
	sample(normalize, "holdout", holdout, "duplicate-input", "  PRIVATE TRAIN 0  ", "private train 0", 409)
	sample(normalize, "holdout", training, "stolen-role", "example", "example", 401)

	finishDaily := func(day string, afterEnqueue func()) int64 {
		t.Helper()
		id, err := registry.start(ctx, "daily:"+day)
		if err != nil {
			t.Fatal(err)
		}
		if afterEnqueue != nil {
			afterEnqueue()
		}
		for range workflow {
			if progressed, err := registry.step(ctx); err != nil || !progressed {
				t.Fatalf("scheduler step = %t, %v", progressed, err)
			}
		}
		for range 3 {
			if worked, err := registry.reviewNext(ctx); err != nil || !worked {
				t.Fatalf("workflow review = %t, %v", worked, err)
			}
		}
		if worked, err := registry.reviewNext(ctx); err != nil || worked {
			t.Fatalf("workflow review was not idempotent = %t, %v", worked, err)
		}
		return id
	}
	first := finishDaily("2026-01-01", func() {
		sample(normalize, "holdout", holdout, "next-audit-0", "  New Requirement 0  ", "  New Requirement 0  ", 201)
	})
	state, err := loadLearnedState(ctx, pool, normalize, false)
	if err != nil || state.Active == nil || state.Generation != 1 {
		t.Fatalf("no signed release was activated: %+v %v", state, err)
	}
	promoted := overview()[normalize]
	if !promoted.Active || promoted.Frozen || promoted.Event.Action != "promoted" || promoted.Review.RunID != first ||
		promoted.Review.Baseline != 0 || promoted.Review.Challenger != 4 || promoted.Review.Holdout != 4 {
		t.Fatalf("unexpected activated workflow overview: %+v", promoted)
	}
	version := call("GET", "/v1/workflows/"+normalize+"/versions/"+*state.Active, "", "", 200)
	var signed signedRelease
	var manifest learnedManifest
	if err := json.Unmarshal([]byte(version), &signed); err != nil || !ed25519.Verify(pub, signed.Manifest, signed.Signature) ||
		json.Unmarshal(signed.Manifest, &manifest) != nil || manifest.RunID != first || manifest.Holdout != 4 ||
		manifest.Baseline != 0 || manifest.Challenger != 4 || len(manifest.Evidence) != 4 || strings.Contains(version, "PRIVATE TRAIN") {
		t.Fatalf("unexpected signed release: %s", version)
	}
	for _, scenario := range []struct{ body, expected string }{
		{`{"name":"normalize-label","input":"  Daily CHECK "}`, `"output":"daily check"`},
		{`{"name":"extract-column","input":"row,FIELD,tail"}`, `"output":"FIELD"`},
	} {
		if actual := call("POST", execute, "", scenario.body, 200); !strings.Contains(actual, scenario.expected) {
			t.Fatalf("incorrect workflow output: %s", actual)
		}
	}
	call("POST", execute, "", `{"name":"extract-column","input":"short"}`, 422)
	call("POST", execute, "", `{"name":"rejected-candidate","input":"holdout rejects this workflow"}`, 404)
	if _, err := pool.Exec(ctx, `UPDATE learned_workflow_release SET signature=$2 WHERE id=$1`, signed.ID, make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	call("POST", execute, "", `{"name":"normalize-label","input":"  Invalid signature  "}`, 503)
	if _, err := pool.Exec(ctx, `UPDATE learned_workflow_release SET signature=$2 WHERE id=$1`, signed.ID, signed.Signature); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		input := fmt.Sprintf("  New Requirement %d  ", i)
		sample(normalize, "holdout", holdout, fmt.Sprintf("next-audit-%d", i), input, input, 201)
	}
	second := finishDaily("2026-01-02", nil)
	rolledBack := overview()[normalize]
	if rolledBack.Active || !rolledBack.Frozen || rolledBack.Event.Action != "automatic_rollback" || rolledBack.Review.RunID != second {
		t.Fatalf("unexpected rollback overview: %+v", rolledBack)
	}
	call("POST", execute, "", `{"name":"normalize-label","input":"  Held back  "}`, 404)
	call("POST", execute, "", `{"name":"extract-column","input":"row,FIELD,tail"}`, 200)
	call("GET", "/v1/workflows/"+normalize+"/reviews", "", "", 401)
	reviews := call("GET", "/v1/workflows/"+normalize+"/reviews", operator, "", 200)
	if !strings.Contains(reviews, "automatic_rollback") || !strings.Contains(reviews, "promoted") {
		t.Fatalf("missing audited promotion or rollback: %s", reviews)
	}
	call("POST", "/v1/workflows/"+normalize+"/resume", operator, `{"expected_generation":1}`, 409)
	call("POST", "/v1/workflows/"+normalize+"/resume", operator, `{"expected_generation":2}`, 200)
	call("POST", "/v1/workflows/"+extract+"/rollback", operator, `{"expected_generation":1}`, 200)
	call("POST", execute, "", `{"name":"extract-column","input":"row,FIELD,tail"}`, 404)
	for i := range 8 {
		call("PUT", fmt.Sprintf("/v1/workflows/unreviewed-%d", i), operator, `{"confirm":true}`, 200)
	}
	bounded := overview()
	if len(bounded) != 6 || bounded[extract].Event.Action != "rollback" {
		t.Fatalf("bounded overview did not retain recent workflow changes: %+v", bounded)
	}
}
