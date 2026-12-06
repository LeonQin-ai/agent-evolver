package deployment

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIntegratedSignedCanaryAndRollback(t *testing.T) {
	db := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	baseSHA, canarySHA := strings.Repeat("1", 64), strings.Repeat("2", 64)
	signed := func(payload string) VerifiedRelease {
		sum := tokenHash(payload)
		return VerifiedRelease{hex.EncodeToString(sum[:]), json.RawMessage(payload), ed25519.Sign(private, []byte(payload))}
	}
	base := signed(fmt.Sprintf(`{"schema":1,"kind":"source-experiment","role":"baseline","artifact_sha256":%q}`, baseSHA))
	candidate := signed(fmt.Sprintf(`{"schema":1,"kind":"source-experiment","role":"candidate","artifact_sha256":%q,"baseline_sha256":%q}`, canarySHA, baseSHA))
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, release := range []VerifiedRelease{base, candidate} {
			if r.URL.Path == "/releases/"+release.ID {
				_ = json.NewEncoder(w).Encode(release)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer registry.Close()
	verify, err := NewRegistryVerifier(registry.URL+"/releases", "", public)
	if err != nil {
		t.Fatal(err)
	}
	var readiness atomic.Bool
	readiness.Store(true)
	origin := func(sha, label string, isCandidate bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ready" {
				if !isCandidate {
					time.Sleep(8 * time.Millisecond)
				}
				if isCandidate && !readiness.Load() {
					http.Error(w, "not ready", 503)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"artifact_sha256": sha})
				return
			}
			_, _ = fmt.Fprint(w, label)
		}))
	}
	stableOrigin, newOrigin := origin(baseSHA, "baseline", false), origin(canarySHA, "candidate", true)
	defer stableOrigin.Close()
	defer newOrigin.Close()
	driverToken, platformToken, operatorToken := strings.Repeat("d", 32), strings.Repeat("p", 32), strings.Repeat("o", 32)
	traffic, err := NewTraffic(db, driverToken, "", []byte(strings.Repeat("t", 32)), map[string]StagedRelease{
		base.ID: {stableOrigin.URL, baseSHA, "/ready"}, candidate.ID: {newOrigin.URL, canarySHA, "/ready"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := traffic.Init(ctx, base.ID); err != nil {
		t.Fatal(err)
	}
	trafficControl := httptest.NewServer(traffic.ControlHandler())
	defer trafficControl.Close()
	driver, err := NewHTTPDriver(trafficControl.URL, driverToken)
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := NewProvider(db, platformToken, driver, verify)
	if err != nil {
		t.Fatal(err)
	}
	if err := bridge.Init(ctx, base.ID); err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(bridge.Handler())
	defer provider.Close()
	controller, err := New(db, provider.URL, platformToken, operatorToken,
		func(ctx context.Context, id string) error { _, err := verify(ctx, id); return err })
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Init(ctx); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	controller.Register(mux)
	call := func(method, path, idempotency, body string, expected int) rollout {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+operatorToken)
		req.Header.Set("Idempotency-Key", idempotency)
		req.Header.Set("Content-Type", "application/json")
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, req)
		var live rollout
		if result.Code != expected || json.Unmarshal(result.Body.Bytes(), &live) != nil {
			t.Fatalf("%s %s: %d %s", method, path, result.Code, result.Body)
		}
		return live
	}
	created := call(http.MethodPost, "/v1/deployments", "create", fmt.Sprintf(`{"candidate":%q,"baseline":%q}`, candidate.ID, base.ID), 202)
	path := fmt.Sprintf("/v1/deployments/%d", created.ID)
	step := func() rollout {
		t.Helper()
		if _, err := db.Exec(ctx, "UPDATE evolver_deployment SET next_probe_at=$2 WHERE id=$1", created.ID, controller.clock().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
		if err := controller.step(ctx); err != nil {
			t.Fatal(err)
		}
		return call(http.MethodGet, path, "", "", 200)
	}
	if live := step(); live.Phase != shadow {
		t.Fatalf("shadow transition missing: %+v", live)
	}
	for range 20 {
		traffic.observe(ctx)
	}
	live := step()
	if live.Gate != "healthy" {
		t.Fatalf("fixture probes did not qualify shadow: %+v", live)
	}
	call(http.MethodPost, path+"/advance", "canary", fmt.Sprintf(`{"expected_version":%d}`, live.Version), 202)
	if live := step(); live.Phase != canary {
		t.Fatalf("canary transition missing: %+v", live)
	}
	var selected string
	for i := range 256 {
		seed := make([]byte, 16)
		seed[0] = byte(i)
		sum := traffic.stickyMAC(seed)
		if bucket(sum) < 500 {
			selected = hex.EncodeToString(append(seed, sum[:16]...))
			break
		}
	}
	if selected == "" {
		t.Fatal("canary fixture requires a sticky bucket")
	}
	user := func(want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/fixture", nil)
		req.AddCookie(&http.Cookie{Name: stickyCookie, Value: selected})
		res := httptest.NewRecorder()
		traffic.PublicHandler().ServeHTTP(res, req)
		if res.Code != 200 || res.Body.String() != want {
			t.Fatalf("routing to %s: %d %s", want, res.Code, res.Body)
		}
	}
	user("candidate")
	readiness.Store(false)
	traffic.observe(ctx)
	if live := step(); live.Target != rolledBack || live.Phase != canary {
		t.Fatalf("rollback not requested: %+v", live)
	}
	if live := step(); live.Phase != rolledBack {
		t.Fatalf("rollback not applied: %+v", live)
	}
	user("baseline")
}
