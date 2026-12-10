package controlplane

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

func TestAutomaticLocalRetryRelease(t *testing.T) {
	dsn := os.Getenv("EVOLVER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set EVOLVER_TEST_DATABASE_URL for PostgreSQL integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	namespace := fmt.Sprintf("evolver_local_retry_test_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE")
	conf, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	conf.ConnConfig.RuntimeParams["search_path"] = namespace
	db, err := pgxpool.NewWithConfig(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	e := engine{db}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	operator, evidence := strings.Repeat("o", 32), strings.Repeat("e", 32)
	routes := e.routes(key, operator, func(mux *http.ServeMux) {
		mux.HandleFunc("POST /v1/evidence/traces", authorizedOperator(evidence, e.ingestTrusted))
	})
	call := func(method, path, token, body string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		routes.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: %d want %d: %s", method, path, res.Code, want, res.Body)
		}
		return res.Body.Bytes()
	}
	run := func(trigger string, signer ed25519.PrivateKey) int64 {
		t.Helper()
		id, err := e.start(ctx, trigger)
		if err != nil {
			t.Fatal(err)
		}
		for range workflow {
			progress, err := e.stepWithLocalRelease(ctx, signer)
			if err != nil || !progress {
				t.Fatalf("advance %s: %v", trigger, err)
			}
		}
		return id
	}
	state := func(active bool) evolutionOverview {
		t.Helper()
		var result evolutionOverview
		body := call(http.MethodGet, "/v1/evolution/overview", "", "", 200)
		if err := json.Unmarshal(body, &result); err != nil || result.RuntimeRetry.Active != active {
			t.Fatalf("expected active=%v: %s (%v)", active, body, err)
		}
		return result
	}
	run("daily:2026-11-24", key)
	state(false)
	for i, added := 0, 0; added < 4; i++ {
		id := fmt.Sprintf("measured-lock-%d", i)
		if !holdout(id) {
			continue
		}
		body := fmt.Sprintf(`{"id":%q,"category":"tool","operation":"file_read_retry","succeeded":false,"retry_succeeded":true}`, id)
		if added == 0 {
			call(http.MethodPost, "/v1/traces", "", body, 400)
			call(http.MethodPost, "/v1/evidence/traces", operator, body, 401)
		}
		call(http.MethodPost, "/v1/evidence/traces", evidence, body, 200)
		added++
		if added == 3 {
			run("daily:2026-11-25", key)
			state(false)
		}
	}
	run("manual:2026-11-26", key)
	run("daily:2026-11-27", nil)
	state(false)
	id := run("daily:2026-11-28", key)
	rollout := state(true).RuntimeRetry.Rollout
	if rollout == nil || rollout.Source != "automatic_daily" || rollout.RunID != id || rollout.Observed != 4 || rollout.Recovered != 4 {
		t.Fatalf("unexpected rollout: %+v", rollout)
	}
	var signed signedRelease
	if err := json.Unmarshal(call(http.MethodGet, "/v1/releases/active", "", "", 200), &signed); err != nil ||
		!ed25519.Verify(pub, signed.Manifest, signed.Signature) || strings.Contains(string(signed.Manifest), "measured-lock-") {
		t.Fatalf("active release signature or evidence privacy failed: %s (%v)", signed.Manifest, err)
	}
	progress := call(http.MethodGet, fmt.Sprintf("/v1/runs/%d/progress", id), operator, "", 200)
	if !strings.Contains(string(progress), `"stage":"local_retry_release"`) {
		t.Fatalf("release milestone missing: %s", progress)
	}
	var linked int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM capability_release_evidence WHERE release_id=$1", signed.ID).Scan(&linked); err != nil || linked != 4 {
		t.Fatalf("linked evidence: %d %v", linked, err)
	}
	decision := `{"category":"tool","idempotency_verified":true,"prior_retries":0}`
	if body := call(http.MethodPost, "/v1/capabilities/retry-eligibility", "", decision, 200); !strings.Contains(string(body), `"retry_allowed":true`) {
		t.Fatalf("daily capability did not affect runtime: %s", body)
	}
	seed := func(prefix, path, token string, recovery bool) {
		t.Helper()
		for n, count := 0, 0; count < 4; n++ {
			id := fmt.Sprintf("%s-%d", prefix, n)
			if !holdout(id) {
				continue
			}
			body := fmt.Sprintf(`{"id":%q,"category":"tool","succeeded":false,"retry_succeeded":%t}`, id, recovery)
			if path != "/v1/traces" {
				body = strings.TrimSuffix(body, "}") + `,"operation":"file_read_retry"}`
			}
			call(http.MethodPost, path, token, body, 200)
			count++
		}
	}
	seed("healthy", "/v1/evidence/traces", evidence, true)
	seed("untrusted-negative", "/v1/traces", "", false)
	retained := run("daily:2026-11-29", key)
	state(true)
	progress = call(http.MethodGet, fmt.Sprintf("/v1/runs/%d/progress", retained), operator, "", 200)
	if !strings.Contains(string(progress), `"stage":"local_retry_review"`) {
		t.Fatalf("healthy review milestone missing: %s", progress)
	}
	run("daily:2026-11-30", key)
	state(true)
	seed("regression", "/v1/evidence/traces", evidence, false)
	rolledBack := run("daily:2026-12-01", key)
	progress = call(http.MethodGet, fmt.Sprintf("/v1/runs/%d/progress", rolledBack), operator, "", 200)
	if !strings.Contains(string(progress), `"stage":"local_retry_rollback"`) {
		t.Fatalf("automatic rollback milestone missing: %s", progress)
	}
	var reviewCount int
	if err := db.QueryRow(ctx, "SELECT count(*) FROM capability_health_review").Scan(&reviewCount); err != nil || reviewCount != 2 {
		t.Fatalf("evidence was reviewed more than once: %d %v", reviewCount, err)
	}
	run("daily:2026-12-02", key)
	if status := state(false); status.RuntimeRetry.Rollout != nil {
		t.Fatalf("inactive capability still projected: %+v", status.RuntimeRetry.Rollout)
	}
	if body := call(http.MethodPost, "/v1/capabilities/retry-eligibility", "", decision, 200); !strings.Contains(string(body), `"retry_allowed":false`) {
		t.Fatalf("automatic rollback did not take effect on next decision: %s", body)
	}
}
