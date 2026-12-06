package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGuardedAutomaticPromotion(t *testing.T) {
	db := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	candidate, baseline := strings.Repeat("a", 64), strings.Repeat("b", 64)
	platformToken, operatorToken := strings.Repeat("p", 32), strings.Repeat("o", 32)
	var clock, lag, samples atomic.Int64
	clock.Store(time.Now().Add(time.Minute).UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	tick := func() { clock.Add(int64(16 * time.Second)) }
	samples.Store(20)
	var live atomic.Value
	live.Store(pending)
	var ready, verified atomic.Bool
	ready.Store(true)
	verified.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+platformToken {
			http.Error(w, "missing platform authorization", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/health") {
			start, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
			if err != nil {
				http.Error(w, "invalid measurement window", http.StatusBadRequest)
				return
			}
			passed, count, rate, lagMS, baselineMS := ready.Load(), samples.Load(), int64(10), int64(100), int64(100)
			_ = json.NewEncoder(w).Encode(health{candidate, live.Load().(phase), start,
				now().Add(-time.Duration(lag.Load())), &passed, &count, &rate, &lagMS, &baselineMS})
			return
		}
		var request platformTransition
		if r.Method != http.MethodPost || r.URL.Path != "/v1/evolver/transitions" ||
			json.NewDecoder(r.Body).Decode(&request) != nil || request.OperationID != r.Header.Get("Idempotency-Key") ||
			(request.ExpectedPhase != pending && request.ExpectedPhase != live.Load().(phase)) {
			http.Error(w, "invalid transition", http.StatusBadRequest)
			return
		}
		live.Store(request.TargetPhase)
		_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": request.OperationID, "phase": request.TargetPhase})
	}))
	defer upstream.Close()
	verify := func(_ context.Context, id string) error {
		if id == baseline || (id == candidate && verified.Load()) {
			return nil
		}
		return errors.New("release seal invalid")
	}
	newController := func(policy ...AutomaticPromotion) *Controller {
		t.Helper()
		c, err := New(db, upstream.URL, platformToken, operatorToken, verify, policy...)
		if err != nil {
			t.Fatal(err)
		}
		c.clock = now
		if err := c.Init(ctx); err != nil {
			t.Fatal(err)
		}
		return c
	}
	controller := newController()
	api := func(method, path, key, body string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		mux := http.NewServeMux()
		controller.Register(mux)
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+operatorToken)
		req.Header.Set("Idempotency-Key", key)
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != expected {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, res.Code, expected, res.Body)
		}
		return res
	}
	parse := func(res *httptest.ResponseRecorder) rollout {
		t.Helper()
		var rec rollout
		if err := json.Unmarshal(res.Body.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	create := fmt.Sprintf(`{"candidate":%q,"baseline":%q,"auto_promote":true}`, candidate, baseline)
	api(http.MethodPost, "/v1/deployments", "initial", create, 409)
	policy := AutomaticPromotion{ShadowDwell: 45 * time.Second, CanaryDwell: 60 * time.Second}
	controller = newController(policy)
	created := parse(api(http.MethodPost, "/v1/deployments", "initial", create, 202))
	if !created.AutoPromote || created.ShadowDwellSeconds != 45 || created.CanaryDwellSeconds != 60 {
		t.Fatalf("deployment did not retain enrollment and dwell times: %+v", created)
	}
	path := fmt.Sprintf("/v1/deployments/%d", created.ID)
	read := func() rollout { return parse(api(http.MethodGet, path, "", "", 200)) }
	step := func(wantPhase, wantTarget phase, wantGate string) {
		t.Helper()
		if err := controller.step(ctx); err != nil {
			t.Fatal(err)
		}
		if rec := read(); rec.Phase != wantPhase || rec.Target != wantTarget || rec.Gate != wantGate {
			t.Fatalf("got %+v, want phase=%s target=%s gate=%s", rec, wantPhase, wantTarget, wantGate)
		}
	}
	step(shadow, shadow, "waiting")
	tick()
	step(shadow, shadow, "healthy")
	controller = newController(AutomaticPromotion{ShadowDwell: time.Second, CanaryDwell: time.Second})
	tick()
	step(shadow, shadow, "healthy") // A restart cannot shorten this deployment's dwell.
	lag.Store(int64(12 * time.Second))
	tick()
	step(shadow, shadow, "healthy") // The observation is recent but predates the dwell cutoff.
	lag.Store(0)
	controller = newController()
	if replayed := parse(api(http.MethodPost, "/v1/deployments", "initial", create, 202)); replayed.ID != created.ID {
		t.Fatal("disabling automatic promotion broke the creation receipt")
	}
	tick()
	step(shadow, shadow, "healthy") // Current controller has paused automatic scheduling.
	controller = newController(policy)
	tick()
	step(shadow, canary, "healthy")
	step(canary, canary, "waiting")
	samples.Store(19)
	for range 4 {
		tick()
		step(canary, canary, "waiting")
	}
	samples.Store(20)
	tick()
	step(canary, stable, "healthy")
	verified.Store(false)
	step(canary, stable, "healthy") // The transition must verify the candidate again before dispatch.
	verified.Store(true)
	tick()
	step(stable, stable, "waiting")
	ready.Store(false)
	tick()
	step(stable, rolledBack, "unhealthy")
	step(rolledBack, rolledBack, "waiting")
	log := api(http.MethodGet, path+"/events", "", "", 200).Body.Bytes()
	var events []struct{ Action, Reason string }
	if err := json.Unmarshal(log, &events); err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int)
	for _, event := range events {
		counts[event.Action+":"+event.Reason]++
	}
	if counts["automatic_advance:canary"] != 1 || counts["automatic_advance:stable"] != 1 ||
		counts["automatic_rollback:runtime readiness failed"] != 1 || counts["transition_retry:release verification failed"] != 1 {
		t.Fatalf("automatic activity absent from deployment audit: %s", log)
	}
	ready.Store(true)
	manual := strings.Replace(create, `,"auto_promote":true`, "", 1)
	if rec := parse(api(http.MethodPost, "/v1/deployments", "manual", manual, 202)); !rec.AutoPromote {
		path = fmt.Sprintf("/v1/deployments/%d", rec.ID)
	} else {
		t.Fatal("manual deployment implicitly enrolled")
	}
	step(shadow, shadow, "waiting")
	clock.Add(int64(time.Minute))
	step(shadow, shadow, "healthy")
}
