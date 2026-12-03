package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRolloutAndAutomaticRollback(t *testing.T) {
	db := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	candidate, baseline := strings.Repeat("a", 64), strings.Repeat("b", 64)
	platformToken, operatorToken := strings.Repeat("p", 32), strings.Repeat("o", 32)
	var clock atomic.Int64
	clock.Store(time.Now().Add(time.Minute).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	tick := func() { clock.Add(int64(16 * time.Second)) }
	var livePhase atomic.Value
	livePhase.Store(pending)
	var readiness atomic.Bool
	readiness.Store(true)
	var shadowCalls atomic.Int64
	var shadowOperation atomic.Value
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+platformToken {
			http.Error(w, "missing auth", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/health") {
			since, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
			if err != nil {
				http.Error(w, "missing since", http.StatusBadRequest)
				return
			}
			samples, rate, latency, base := int64(100), int64(10), int64(100), int64(100)
			ready := readiness.Load()
			_ = json.NewEncoder(w).Encode(health{candidate, livePhase.Load().(phase), since, now(), &ready, &samples, &rate, &latency, &base})
			return
		}
		if r.URL.Path != "/v1/evolver/transitions" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var request platformTransition
		traffic := map[phase]int{shadow: 0, canary: 500, stable: 10000, rolledBack: 0}
		if json.NewDecoder(r.Body).Decode(&request) != nil ||
			request.OperationID != r.Header.Get("Idempotency-Key") || request.OperationID == "" ||
			request.UserTrafficBPS != traffic[request.TargetPhase] ||
			request.Candidate != candidate || request.Baseline != baseline {
			http.Error(w, "wrong transition command", http.StatusBadRequest)
			return
		}
		if request.TargetPhase == shadow {
			if shadowCalls.Add(1) == 1 {
				// Model an operation applied remotely with its reply lost.
				shadowOperation.Store(request.OperationID)
				livePhase.Store(shadow)
				http.Error(w, "reply lost", http.StatusBadGateway)
				return
			}
			if request.OperationID != shadowOperation.Load().(string) {
				http.Error(w, "retry changed operation ID", http.StatusConflict)
				return
			}
		} else if livePhase.Load().(phase) != request.ExpectedPhase {
			http.Error(w, "wrong phase", http.StatusConflict)
			return
		}
		livePhase.Store(request.TargetPhase)
		_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": request.OperationID, "phase": request.TargetPhase})
	}))
	defer provider.Close()
	verify := func(_ context.Context, id string) error {
		if id == candidate || id == baseline {
			return nil
		}
		return errors.New("unknown release")
	}
	createController := func() *Controller {
		t.Helper()
		c, err := New(db, provider.URL, platformToken, operatorToken, verify)
		if err != nil {
			t.Fatal(err)
		}
		c.clock = now
		if err := c.Init(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	controller := createController()
	api := func(method, path, token, key, body string, status int) []byte {
		t.Helper()
		mux := http.NewServeMux()
		controller.Register(mux)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != status {
			t.Fatalf("%s %s: status %d, want %d, body %s", method, path, res.Code, status, res.Body)
		}
		return res.Body.Bytes()
	}
	parse := func(body []byte) rollout {
		t.Helper()
		var stage rollout
		if err := json.Unmarshal(body, &stage); err != nil {
			t.Fatal(err)
		}
		return stage
	}
	step := func() {
		t.Helper()
		if err := controller.step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	create := fmt.Sprintf(`{"candidate":%q,"baseline":%q}`, candidate, baseline)
	api(http.MethodPost, "/v1/deployments", "wrong", "create", create, 401)
	api(http.MethodPost, "/v1/deployments", operatorToken, "unverified", strings.Replace(create, baseline, strings.Repeat("c", 64), 1), 422)
	created := parse(api(http.MethodPost, "/v1/deployments", operatorToken, "create", create, 202))
	duplicate := parse(api(http.MethodPost, "/v1/deployments", operatorToken, "create", create, 202))
	if duplicate.ID != created.ID || duplicate.Phase != pending || duplicate.Target != shadow {
		t.Fatalf("unexpected duplicate record %+v", duplicate)
	}
	path := "/v1/deployments/" + strconv.FormatInt(created.ID, 10)
	read := func() rollout {
		return parse(api(http.MethodGet, path, operatorToken, "", "", 200))
	}
	step()
	if got := read(); got.Phase != pending || livePhase.Load().(phase) != shadow {
		t.Fatalf("expected lost acknowledgement to remain pending: %+v", got)
	}
	controller = createController()
	tick()
	step()
	if got := read(); got.Phase != shadow || shadowCalls.Load() != 2 {
		t.Fatalf("expected shadow after same operation replay: %+v", got)
	}
	advance := func(rec rollout, key string, status int) {
		t.Helper()
		request := fmt.Sprintf(`{"expected_version":%d}`, rec.Version)
		api(http.MethodPost, path+"/advance", operatorToken, key, request, status)
	}
	advance(read(), "early", 409)
	for _, expected := range []phase{canary, stable} {
		tick()
		step()
		before := read()
		if before.Gate != "healthy" {
			t.Fatalf("expected healthy gate: %+v", before)
		}
		advance(before, "advance-"+string(expected), 202)
		advance(before, "stale-"+string(expected), 409)
		step()
		if got := read(); got.Phase != expected {
			t.Fatalf("expected %s, got %+v", expected, got)
		}
	}
	readiness.Store(false)
	tick()
	step()
	if got := read(); got.Phase != stable || got.Target != rolledBack || got.Gate != "unhealthy" {
		t.Fatalf("expected scheduled automatic rollback: %+v", got)
	}
	step()
	if got := read(); got.Phase != rolledBack || livePhase.Load().(phase) != rolledBack {
		t.Fatalf("expected remotely acknowledged rollback: %+v", got)
	}
	if events := string(api(http.MethodGet, path+"/events", operatorToken, "", "", 200)); !strings.Contains(events, "automatic_rollback") || !strings.Contains(events, "transition_retry") {
		t.Fatalf("missing audit events: %s", events)
	}
}

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("EVOLVER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set EVOLVER_TEST_DATABASE_URL for PostgreSQL integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	namespace := pgx.Identifier{fmt.Sprintf("evolver_deployment_test_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE") })
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = namespace
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}
