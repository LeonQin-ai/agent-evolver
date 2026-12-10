package controlplane

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPersistentDAG(t *testing.T) {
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
	namespace := fmt.Sprintf("evolver_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE")

	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = namespace
	open := func() *pgxpool.Pool {
		db, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	db := open()
	if _, err := db.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	publicKey, privateKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	operatorToken := strings.Repeat("x", 32)
	evidenceToken := strings.Repeat("y", 32)
	call := func(method, path, key, body string, want int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Authorization", "Bearer "+operatorToken)
		if path == "/v1/evidence/traces" {
			req.Header.Set("Authorization", "Bearer "+evidenceToken)
		}
		res := httptest.NewRecorder()
		current := engine{db}
		current.routes(privateKey, operatorToken, func(mux *http.ServeMux) {
			mux.HandleFunc("POST /v1/evidence/traces", authorizedOperator(evidenceToken, current.ingestTrusted))
		}).ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s: got %d: %s", method, path, res.Code, res.Body)
		}
		return res
	}
	overview := func(wanted ...string) string {
		t.Helper()
		response := httptest.NewRecorder()
		(engine{db}).routes(privateKey, operatorToken).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/evolution/overview", nil))
		body := response.Body.String()
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("desktop overview returned %d: %s", response.Code, body)
		}
		for _, field := range wanted {
			if !strings.Contains(body, field) {
				t.Fatalf("desktop overview lacks %q: %s", field, body)
			}
		}
		return body
	}
	overview(`"schema":1`, `"min_failures":2`, `"last_change":null`, `"latest_daily":null`, `"runtime_retry":{"active":false,"rollout":null}`)
	for i := 0; i < 60; i++ {
		body := fmt.Sprintf(`{"id":"task-%d","category":"timeout","succeeded":false,"retry_succeeded":true}`, i)
		call(http.MethodPost, "/v1/traces", "", body, 200)
	}
	call(http.MethodPost, "/v1/traces", "", `{"id":"task-0","category":"timeout","succeeded":false,"retry_succeeded":true}`, 200)
	call(http.MethodPost, "/v1/traces", "", `{"id":"task-0","category":"timeout","succeeded":true}`, 409)
	advance := func() {
		if ok, err := (engine{db}).step(ctx); !ok || err != nil {
			t.Fatalf("step: %t %v", ok, err)
		}
	}
	ordinary := call(http.MethodPost, "/v1/runs", "unsigned-evidence", "", 202).Header().Get("Location")
	for range workflow {
		advance()
	}
	if lessons := call(http.MethodGet, "/v1/lessons", "", "", 200); strings.TrimSpace(lessons.Body.String()) != "[]" {
		t.Fatalf("ordinary telemetry created a verified lesson: %s", lessons.Body)
	}
	call(http.MethodPost, ordinary+"/release", "", `{"confirm":true}`, 409)
	for i, added := 0, 0; added < 4; i++ {
		id := fmt.Sprintf("checked-timeout-%d", i)
		if !holdout(id) {
			continue
		}
		body := fmt.Sprintf(`{"id":%q,"category":"timeout","succeeded":false,"retry_succeeded":true}`, id)
		call(http.MethodPost, "/v1/evidence/traces", "", body, 200)
		added++
	}
	created := call(http.MethodPost, "/v1/runs", "test", "", 202)
	path := created.Header().Get("Location")
	if second := call(http.MethodPost, "/v1/runs", "test", "", 202); second.Header().Get("Location") != path {
		t.Fatal("idempotent request created another run")
	}
	advance()
	db.Close()
	db = open()
	for range len(workflow) - 1 {
		advance()
	}
	var report struct {
		CompletedAt *time.Time `json:"completed_at"`
	}
	response := call(http.MethodGet, path, "", "", 200)
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil || report.CompletedAt == nil {
		t.Fatalf("run did not complete: %v %s", err, response.Body)
	}
	var selection struct {
		Tasks map[string]struct{ Result json.RawMessage } `json:"tasks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &selection); err != nil {
		t.Fatal(err)
	}
	var result struct{ Candidate *evaluation }
	if err := json.Unmarshal(selection.Tasks["select"].Result, &result); err != nil ||
		result.Candidate == nil || result.Candidate.Category != "timeout" ||
		result.Candidate.Observed != 4 || result.Candidate.Observed != result.Candidate.Recovered {
		t.Fatalf("candidate: %+v, error: %v", result.Candidate, err)
	}
	if lessons := call(http.MethodGet, "/v1/lessons", "", "", 200); !strings.Contains(lessons.Body.String(), `"category":"timeout"`) ||
		!strings.Contains(lessons.Body.String(), `"checked-timeout-`) || strings.Contains(lessons.Body.String(), `"task-`) {
		t.Fatalf("validated lesson missing: %s", lessons.Body)
	}
	t.Run("verified lesson delivery", func(t *testing.T) {
		var requests, withdrawals atomic.Int32
		token := strings.Repeat("m", 32)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/v1/memory/evolution-lessons/revoke" {
				withdrawals.Add(1)
				var removal struct {
					RunID string `json:"run_id"`
				}
				if req.Header.Get("Authorization") != "Bearer "+token || json.NewDecoder(req.Body).Decode(&removal) != nil ||
					(removal.RunID != strings.TrimPrefix(path, "/v1/runs/") && removal.RunID != strings.TrimPrefix(ordinary, "/v1/runs/")) {
					http.Error(w, "invalid retraction", http.StatusBadRequest)
					return
				}
				writeJSON(w, 200, map[string]any{"ok": true, "duplicate": false, "deprecated": true, "record_id": "mem_evolver_fixture"})
				return
			}
			requests.Add(1)
			var lesson memoryLesson
			if req.URL.Path != "/v1/memory/evolution-lessons" || req.Header.Get("Authorization") != "Bearer "+token ||
				json.NewDecoder(req.Body).Decode(&lesson) != nil || lesson.RunID != strings.TrimPrefix(path, "/v1/runs/") ||
				lesson.Category != "timeout" || len(lesson.SourceTraces) < 2 {
				http.Error(w, "invalid fixture lesson", http.StatusBadRequest)
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true, "duplicate": true, "record_id": "mem_evolver_fixture"})
		}))
		defer server.Close()
		publisher, err := newLessonSync(server.URL, token)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := publisher.reconcile(ctx, engine{db}); err != nil {
				t.Fatal(err)
			}
		}
		if requests.Load() != 1 {
			t.Fatalf("want one publication after a remote duplicate, got %d", requests.Load())
		}
		legacyID, err := strconv.ParseInt(strings.TrimPrefix(ordinary, "/v1/runs/"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO evolution_lesson(run_id,category,lesson) VALUES($1,'timeout','{}'::jsonb)`, legacyID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `INSERT INTO evolution_lesson_delivery(destination,run_id,delivered_at)
			VALUES($1,$2,clock_timestamp())`, publisher.destination, legacyID); err != nil {
			t.Fatal(err)
		}
		revokePath := "/v1/lessons/" + strings.TrimPrefix(path, "/v1/runs/") + "/revoke"
		call(http.MethodPost, revokePath, "", `{"reason":"invalid_evidence"}`, 200)
		if replay := call(http.MethodPost, revokePath, "", `{"reason":"superseded"}`, 200).Body.String(); !strings.Contains(replay, `"reason":"invalid_evidence"`) {
			t.Fatalf("revocation audit was overwritten: %s", replay)
		}
		for range 2 {
			if err := publisher.reconcile(ctx, engine{db}); err != nil {
				t.Fatal(err)
			}
		}
		if requests.Load() != 1 || withdrawals.Load() != 2 {
			t.Fatalf("unexpected deliveries after revocation: import=%d retire=%d", requests.Load(), withdrawals.Load())
		}
		if lessons := call(http.MethodGet, "/v1/lessons", "", "", 200); strings.TrimSpace(lessons.Body.String()) != "[]" {
			t.Fatalf("retired or legacy lessons are still exposed: %s", lessons.Body)
		}
	})
	t.Run("signed release and rollback", func(t *testing.T) {
		unauthorized := httptest.NewRecorder()
		(engine{db}).routes(privateKey, operatorToken).ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost, path+"/release", nil))
		if unauthorized.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401, got %d", unauthorized.Code)
		}
		response := call(http.MethodPost, path+"/release", "", `{"confirm":true}`, 200)
		var release signedRelease
		if err := json.Unmarshal(response.Body.Bytes(), &release); err != nil ||
			!ed25519.Verify(publicKey, release.Manifest, release.Signature) ||
			release.ID != releaseHash(release.Manifest) {
			t.Fatalf("invalid signed release: %v", err)
		}
		activate := fmt.Sprintf(`{"expected":"","target":%q}`, release.ID)
		call(http.MethodPost, "/v1/releases/activate", "", activate, 200)
		call(http.MethodPost, "/v1/releases/activate", "", activate, 409)
		call(http.MethodGet, "/v1/releases/active", "", "", 200)
		retry := call(http.MethodPost, "/v1/capabilities/retry-eligibility", "", `{"category":"timeout","idempotency_verified":true,"prior_retries":0}`, 200)
		if !strings.Contains(retry.Body.String(), `"retry_allowed":true`) {
			t.Fatalf("active capability did not apply: %s", retry.Body)
		}
		retry = call(http.MethodPost, "/v1/capabilities/retry-eligibility", "", `{"category":"timeout","idempotency_verified":false,"prior_retries":0}`, 200)
		if !strings.Contains(retry.Body.String(), `"retry_allowed":false`) {
			t.Fatalf("capability exceeded its permitted scope: %s", retry.Body)
		}
		rollback := fmt.Sprintf(`{"expected":%q}`, release.ID)
		call(http.MethodPost, "/v1/releases/rollback", "", rollback, 200)
		if got := strings.TrimSpace(call(http.MethodGet, "/v1/releases/active", "", "", 200).Body.String()); got != `{"active":null}` {
			t.Fatalf("rollback left unexpected active value: %s", got)
		}
		response = call(http.MethodGet, "/v1/releases/events", "", "", 200)
		var entries []struct{ Action string }
		if err := json.Unmarshal(response.Body.Bytes(), &entries); err != nil ||
			len(entries) != 2 || entries[0].Action != "rollback" || entries[1].Action != "activate" {
			t.Fatalf("unexpected release audit: %s", response.Body)
		}
	})
	t.Run("independent ready nodes can run while a sibling is busy", func(t *testing.T) {
		e := engine{db}
		id, err := e.start(ctx, "manual:parallel-nodes")
		if err != nil {
			t.Fatal(err)
		}
		advance()
		advance()
		claim, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer claim.Rollback(ctx)
		if _, err := claim.Exec(ctx, `SELECT 1 FROM evolution_task WHERE run_id=$1 AND name='meta' FOR NO KEY UPDATE`, id); err != nil {
			t.Fatal(err)
		}
		call, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if ok, err := e.step(call); !ok || err != nil {
			t.Fatalf("an independent node was blocked: %v %v", ok, err)
		}
		var phase string
		if err := db.QueryRow(ctx, "SELECT state FROM evolution_task WHERE run_id=$1 AND name='research'", id).Scan(&phase); err != nil || phase != "completed" {
			t.Fatalf("research node did not complete alongside the meta claim: %q %v", phase, err)
		}
		if err := claim.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		for range len(workflow) - 3 {
			advance()
		}
	})
	t.Run("prioritized event and cancellation", func(t *testing.T) {
		manual := call(http.MethodPost, "/v1/runs", "low-priority", "", 202)
		event := `{"event_id":"example","type":"runtime_failure"}`
		priority := call(http.MethodPost, "/v1/events", "", event, 202)
		priorityPath := priority.Header().Get("Location")
		if again := call(http.MethodPost, "/v1/events", "", event, 202); again.Header().Get("Location") != priorityPath {
			t.Fatal("event enqueued twice")
		}
		advance()
		if got := call(http.MethodGet, priorityPath, "", "", 200); !strings.Contains(got.Body.String(), `"state":"completed"`) {
			t.Fatal("event run did not take priority")
		}
		call(http.MethodPost, priorityPath+"/cancel", "", "", 200)
		call(http.MethodPost, manual.Header().Get("Location")+"/cancel", "", "", 200)
		if state, err := (engine{db}).step(ctx); state || err != nil {
			t.Fatalf("cancelled run still fenced to worker: %t %v", state, err)
		}
	})

	t.Run("daily schedule", func(t *testing.T) {
		workerCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		var refreshAttempts int
		refresh := func(context.Context) error {
			refreshAttempts++
			if refreshAttempts == 1 {
				return fmt.Errorf("desktop is still starting")
			}
			return nil
		}
		go func() {
			defer close(done)
			(engine{db}).work(workerCtx, time.UTC, time.Time{}, refresh, nil, 5*time.Second)
		}()
		date := "daily:" + time.Now().UTC().Format(time.DateOnly)
		var count int
		for workerCtx.Err() == nil {
			err = db.QueryRow(workerCtx, "SELECT count(*) FROM evolution_run WHERE trigger_key=$1 AND completed_at IS NOT NULL", date).Scan(&count)
			if err != nil || count == 1 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		stop()
		<-done
		if err != nil || count != 1 {
			t.Fatalf("daily run did not complete: count=%d, error=%v", count, err)
		}
		if refreshAttempts != 2 {
			t.Fatalf("daily schedule did not wait for the desktop source: got %d refresh attempts", refreshAttempts)
		}
		a := automaticResearch{engine: engine{db}}
		job, err := a.claim(ctx)
		if err != nil || job.Attempt != 1 || job.Category != "timeout" {
			t.Fatalf("automatic research job not claimed: %+v %v", job, err)
		}
		if _, err := db.Exec(ctx, "UPDATE evolution_research_job SET lease_until=now() WHERE id=$1", job.ID); err != nil {
			t.Fatal(err)
		}
		recovered, err := a.claim(ctx)
		if err != nil || recovered.Attempt != 2 || recovered.ID != job.ID {
			t.Fatalf("automatic research lease did not recover: %+v %v", recovered, err)
		}
	})

	t.Run("online discovery strategy promotion and rollback", func(t *testing.T) {
		seed := func(prefix, category string, count int, recovered bool, partition func(string) bool) {
			for i, inserted := 0, 0; inserted < count; i++ {
				key := fmt.Sprintf("%s-%d", prefix, i)
				if !partition(key) {
					continue
				}
				body := fmt.Sprintf(`{"id":%q,"category":%q,"succeeded":false,"retry_succeeded":%t}`, key, category, recovered)
				call(http.MethodPost, "/v1/evidence/traces", "", body, 200)
				inserted++
			}
		}
		seed("train-good", "recoverable", 5, true, strategyTraining)
		seed("train-bad", "unrecoverable", 2, false, strategyTraining)
		seed("audit-bad", "unrecoverable", 12, false, strategyAudit)
		revision, err := (engine{db}).start(ctx, "daily:2026-12-31")
		if err != nil {
			t.Fatal(err)
		}
		promote := fmt.Sprintf("/v1/runs/%d", revision)
		overview(`"state":"pending"`, `"stages_completed":0`, `"date":"2026-12-31"`)
		stale := call(http.MethodPost, "/v1/runs", "strategy-stale", "", 202).Header().Get("Location")
		for range 2 * len(workflow) {
			advance()
		}
		public := overview(`"outcome":"promoted"`, `"action":"promote"`, `"trigger":"daily"`, `"from_min_failures":2`,
			`"to_min_failures":3`, `"audit_samples":12`, `"net_recovery_gain":12`, `"lost_recoveries":0`, `"stages_completed":10`,
			`"category":"timeout"`)
		for _, private := range []string{"audit-bad-", "train-good-", "strategy-stale", operatorToken, "source_traces", "dependencies"} {
			if strings.Contains(public, private) {
				t.Fatalf("desktop summary exposed %q", private)
			}
		}
		type activeStrategy struct {
			strategyPin
			Frozen bool `json:"frozen"`
		}
		current := func() activeStrategy {
			t.Helper()
			var state activeStrategy
			response := call(http.MethodGet, "/v1/strategy", "", "", 200)
			if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil {
				t.Fatal(err)
			}
			return state
		}
		if state := current(); state.Revision != revision || state.Threshold != 3 || state.Generation != 1 {
			t.Fatalf("independent evidence did not promote challenger: %+v", state)
		}
		if staleReport := call(http.MethodGet, stale, "", "", 200); !strings.Contains(staleReport.Body.String(), `"stale_baseline"`) {
			t.Fatalf("stale runs must stay pinned without reactivating: %s", staleReport.Body)
		}
		proposals := func(path string) string {
			t.Helper()
			var run struct {
				Tasks map[string]struct{ Result json.RawMessage } `json:"tasks"`
			}
			if err := json.Unmarshal(call(http.MethodGet, path, "", "", 200).Body.Bytes(), &run); err != nil {
				t.Fatal(err)
			}
			return string(run.Tasks["propose"].Result)
		}
		if got := proposals(promote); !strings.Contains(got, `"unrecoverable"`) {
			t.Fatalf("promotion changed the already-pinned baseline run: %s", got)
		}
		fresh := call(http.MethodPost, "/v1/runs", "strategy-next", "", 202).Header().Get("Location")
		if report := call(http.MethodGet, fresh, "", "", 200); !strings.Contains(report.Body.String(), fmt.Sprintf(`"strategy_revision":%d`, revision)) {
			t.Fatalf("new runs did not pin revision %d: %s", revision, report.Body)
		}
		for range len(workflow) {
			advance()
		}
		if got := proposals(fresh); strings.Contains(got, `"unrecoverable"`) || !strings.Contains(got, `"recoverable"`) {
			t.Fatalf("new revision did not change the actual discovery proposals: %s", got)
		}
		call(http.MethodPost, "/v1/strategy/rollback", "", `{"expected_generation":0}`, 409)
		call(http.MethodPost, "/v1/strategy/rollback", "", `{"expected_generation":1}`, 200)
		overview(`"action":"rollback"`, `"trigger":"manual"`, `"from_min_failures":3`, `"to_min_failures":2`, `"frozen":true`)
		if state := current(); state.Revision != 0 || state.Threshold != 2 || !state.Frozen {
			t.Fatalf("rollback did not restore and freeze the prior revision: %+v", state)
		}
		call(http.MethodPost, "/v1/strategy/resume", "", `{"expected_generation":2}`, 200)
		overview(`"action":"resume"`, `"frozen":false`)
		again := call(http.MethodPost, "/v1/runs", "strategy-reuse", "", 202).Header().Get("Location")
		for range len(workflow) {
			advance()
		}
		if report := call(http.MethodGet, again, "", "", 200); !strings.Contains(report.Body.String(), `"insufficient_fresh_evidence"`) {
			t.Fatalf("consumed strategy evidence was reused: %s", report.Body)
		}
	})

	t.Run("bounded failed node is archived without blocking the queue", func(t *testing.T) {
		e := engine{db}
		id, err := e.start(ctx, "daily:2025-01-01")
		if err != nil {
			t.Fatal(err)
		}
		advance()
		if _, err := db.Exec(ctx, `UPDATE evolution_task SET result='"invalid prior fixture"'::jsonb
			WHERE run_id=$1 AND name='collect'`, id); err != nil {
			t.Fatal(err)
		}
		for attempt := 1; attempt <= 3; attempt++ {
			advance()
			if ok, err := e.step(ctx); ok || err != nil {
				t.Fatalf("retry happened before backoff or after exhaustion: %v %v", ok, err)
			}
			if attempt < 3 {
				if _, err := db.Exec(ctx, `UPDATE evolution_task SET retry_at='epoch' WHERE run_id=$1 AND name='diagnose'`, id); err != nil {
					t.Fatal(err)
				}
			}
		}
		result, err := e.readRunProgress(ctx, id, runProgressFilter{Limit: 100})
		if err != nil || result.Run.State != "failed" || result.Run.FailedAt == nil {
			t.Fatalf("exhausted run was not marked failed: %+v %v", result.Run, err)
		}
		failed := 0
		for _, event := range result.Events {
			if event.Stage == "diagnose" && event.Event == "failed" {
				failed++
			}
		}
		if failed != 3 {
			t.Fatalf("audit has %d failed attempts, want 3", failed)
		}
		archive, err := newDailyArchive(e, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := archive.export(ctx); err != nil {
			t.Fatal(err)
		}
		files, err := filepath.Glob(filepath.Join(archive.directory, fmt.Sprintf("daily-2025-01-01-run-%d-*.json", id)))
		if err != nil || len(files) != 1 {
			t.Fatalf("terminal run archive missing: %v %v", files, err)
		}
	})

	t.Run("native telemetry v2 retains failed steps in successful tasks", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("version") != "2" {
				http.Error(w, "expected v2", http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"version":2,"records":[{"id":9,"ts":12345,"status":"DONE","input":"sensitive prompt","spans":[
				{"id":1,"name":"task.run","status":1,"duration_ms":180,"tokens_in":20,"tokens_out":8},
				{"id":2,"name":"workflow.step","status":1,"duration_ms":140,"step_id":3},
				{"id":3,"name":"tool.private-name","command":"sensitive command","status":-1,"duration_ms":25,"parent_id":2,"step_id":3}
			]}],"next_cursor":"v1.123","has_more":false,"skipped_records":0}`))
		}))
		defer server.Close()
		source, err := newLightAgent(server.URL, "span-fixture", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := source.collect(ctx, engine{db}); err != nil {
			t.Fatal(err)
		}
		var failed, parent string
		if err := db.QueryRow(ctx, `SELECT t.metrics::text, p.id FROM evolution_trace t
			JOIN evolution_trace p ON p.id=t.metrics->>'parent'
			WHERE t.metrics->>'stage'='tool' AND NOT t.succeeded AND p.metrics->>'stage'='workflow'`).Scan(&failed, &parent); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(failed, "private-name") || strings.Contains(failed, "sensitive") || parent == "" {
			t.Fatalf("metadata lost its privacy or relation: %s", failed)
		}
		body := call(http.MethodGet, "/v1/observations", "", "", 200).Body.String()
		for _, fragment := range []string{`"stage":"tool"`, `"stage":"task"`, `"tokens_in":20`, `"p95_ms":25`, `"p99_ms":180`} {
			if !strings.Contains(body, fragment) {
				t.Errorf("summary is missing %s: %s", fragment, body)
			}
		}
	})

	t.Run("lossless native trace paging", func(t *testing.T) {
		var calls atomic.Int32
		var expired atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/trace/history/page" || r.URL.Query().Get("limit") != "100" {
				http.NotFound(w, r)
				return
			}
			calls.Add(1)
			if expired.Load() {
				w.WriteHeader(http.StatusConflict)
				return
			}
			rows := []map[string]any{}
			var next string
			var offset, count int
			more := true
			switch r.URL.Query().Get("after") {
			case "":
				next, count = "first page", 100
			case "first page":
				next, offset, count = "second", 100, 100
			case "second":
				next = "empty scanned page"
			case "empty scanned page":
				next, offset, count, more = "finished", 200, 5, false
			case "finished":
				next, more = "finished", false
			default:
				t.Error("unexpected native trace cursor")
				http.Error(w, "bad cursor", 400)
				return
			}
			for i := range count {
				rows = append(rows, map[string]any{"id": offset + i, "status": "DONE", "ts": 1700000000000, "spans": []any{}})
			}
			writeJSON(w, 200, map[string]any{"records": rows, "next_cursor": next, "has_more": more})
		}))
		defer server.Close()
		adapter, err := newLightAgent(server.URL, "paged-native", "")
		if err != nil {
			t.Fatal(err)
		}
		traceCount := func() int {
			t.Helper()
			var count int
			if err := db.QueryRow(ctx, "SELECT count(*) FROM evolution_trace WHERE id LIKE 'la-%'").Scan(&count); err != nil {
				t.Fatal(err)
			}
			return count
		}
		baseline := traceCount()
		if err := adapter.collect(ctx, engine{db}); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 4 || traceCount()-baseline != 205 {
			t.Fatalf("journal backlog interrupted: page requests=%d, trace count=%d", calls.Load(), traceCount())
		}
		restarted, err := newLightAgent(server.URL, "paged-native", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := restarted.collect(ctx, engine{db}); err != nil || calls.Load() != 5 || traceCount()-baseline != 205 {
			t.Fatalf("restarted collector lost its position: %v, pages=%d, traces=%d", err, calls.Load(), traceCount())
		}
		expired.Store(true)
		if err := restarted.collect(ctx, engine{db}); err == nil || !strings.Contains(err.Error(), "cursor expired") {
			t.Fatalf("cursor expiration was hidden: %v", err)
		}
		var cursor string
		if err := db.QueryRow(ctx, "SELECT cursor FROM evolution_trace_cursor WHERE source='paged-native'").Scan(&cursor); err != nil ||
			cursor != "finished" {
			t.Fatalf("cursor position was lost after journal expiration: %q %v", cursor, err)
		}
	})
	t.Run("measured source latency creates a research objective", func(t *testing.T) {
		if _, err := db.Exec(ctx, `INSERT INTO evolution_trace(id,category,succeeded,metrics)
			SELECT 'latency-fixture-'||n,'task',true,jsonb_build_object('source','latency-source','stage','task',
				'elapsed_ms', CASE WHEN n<=20 THEN 100 ELSE 180 END,
				'recorded_ms',(EXTRACT(EPOCH FROM (now()-CASE WHEN n<=20 THEN interval '3 days' ELSE interval '1 hour' END))*1000)::bigint)
			FROM generate_series(1,40) n`); err != nil {
			t.Fatal(err)
		}
		e := engine{db}
		id, err := e.start(ctx, "daily:2025-01-02")
		if err != nil {
			t.Fatal(err)
		}
		for range workflow {
			advance()
		}
		if _, err := db.Exec(ctx, enqueuePerformanceResearch); err != nil {
			t.Fatal(err)
		}
		var signal performanceSignal
		if err := db.QueryRow(ctx, `SELECT performance_signal FROM evolution_research_job
			WHERE run_id=$1 AND category='performance_regression'`, id).Scan(&signal); err != nil {
			t.Fatal(err)
		}
		if signal != (performanceSignal{HistoricalP95MS: 100, CurrentP95MS: 180, HistoricalN: 20, CurrentN: 20}) {
			t.Fatalf("unexpected measured objective: %+v", signal)
		}
	})
}

func TestSelectionRequiresHoldoutEvidence(t *testing.T) {
	result, err := execute("select", []byte(`{"evaluate":[
		{"category":"small-sample","observed":2,"recovered":2},
		{"category":"half","observed":4,"recovered":2}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"candidate":null,"action":"review_only"}` {
		t.Fatalf("unexpected selection: %s", data)
	}
}
