package deployment

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestIntegratedSignedCanaryAndRollback(t *testing.T) {
	db := testPool(t)
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	builderPublic, builder, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	tools := compileDeploymentTools(t)
	baseSource, baseSHA := runtimeArchive(t, "baseline")
	candidateSource, canarySHA := runtimeArchive(t, "candidate")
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
	stableOrigin := tools.stage(t, registry.URL+"/releases", public, builder, base, baseSource, baseSHA)
	newOrigin := tools.stage(t, registry.URL+"/releases", public, builder, candidate, candidateSource, canarySHA)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	driverToken, platformToken, operatorToken := strings.Repeat("d", 32), strings.Repeat("p", 32), strings.Repeat("o", 32)
	traffic, err := NewTrafficWithBuildKey(db, driverToken, "", []byte(strings.Repeat("t", 32)), map[string]StagedRelease{
		base.ID: {stableOrigin.URL, baseSHA, "/ready"}, candidate.ID: {newOrigin.URL, canarySHA, "/ready"},
	}, builderPublic)
	if err != nil {
		t.Fatal(err)
	}
	legitimate := traffic.origins[candidate.ID]
	unattested := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"artifact_sha256": canarySHA})
	}))
	defer unattested.Close()
	unattestedURL, err := legitimate.probe.Parse(unattested.URL)
	if err != nil {
		t.Fatal(err)
	}
	withoutProof := legitimate
	withoutProof.probe = unattestedURL
	traffic.origins[candidate.ID] = withoutProof
	if _, err := traffic.probe(ctx, candidate.ID); err == nil {
		t.Fatal("a matching artifact label is insufficient in attestation mode")
	}
	traffic.origins[candidate.ID] = legitimate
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
	var selected, control string
	for i := range 256 {
		seed := make([]byte, 16)
		seed[0] = byte(i)
		sum := traffic.stickyMAC(seed)
		if bucket(sum) < 500 && selected == "" {
			selected = hex.EncodeToString(append(seed, sum[:16]...))
		} else if bucket(sum) >= 500 && control == "" {
			control = hex.EncodeToString(append(seed, sum[:16]...))
		}
		if selected != "" && control != "" {
			break
		}
	}
	if selected == "" || control == "" {
		t.Fatal("canary fixture requires sticky buckets for both origins")
	}
	user := func(cookie, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/fixture", nil)
		req.AddCookie(&http.Cookie{Name: stickyCookie, Value: cookie})
		res := httptest.NewRecorder()
		traffic.PublicHandler().ServeHTTP(res, req)
		if res.Code != 200 || res.Body.String() != want {
			t.Fatalf("routing to %s: %d %s", want, res.Code, res.Body)
		}
	}
	for range 20 {
		user(selected, "candidate")
		user(control, "baseline")
	}
	traffic.observe(ctx)
	live = step()
	if live.Gate != "healthy" {
		t.Fatalf("real proxy requests did not qualify the canary: %+v", live)
	}
	call(http.MethodPost, path+"/advance", "stable", fmt.Sprintf(`{"expected_version":%d}`, live.Version), 202)
	if live := step(); live.Phase != stable {
		t.Fatalf("stable transition missing: %+v", live)
	}
	user(control, "candidate")
	if err := os.WriteFile(newOrigin.FailMarker, []byte("unhealthy"), 0600); err != nil {
		t.Fatal(err)
	}
	traffic.observe(ctx)
	if live := step(); live.Target != rolledBack || live.Phase != stable {
		t.Fatalf("rollback not requested: %+v", live)
	}
	if live := step(); live.Phase != rolledBack {
		t.Fatalf("rollback not applied: %+v", live)
	}
	user(selected, "baseline")
}
