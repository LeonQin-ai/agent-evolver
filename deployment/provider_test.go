package deployment

import (
	"bytes"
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

func TestProviderSignedReleaseAndDurableAcknowledgement(t *testing.T) {
	db := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	public, secret, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	registryToken, driverToken, providerToken := strings.Repeat("r", 32), strings.Repeat("d", 32), strings.Repeat("p", 32)
	manifest := func(payload string) VerifiedRelease {
		digest := tokenHash(payload)
		return VerifiedRelease{hex.EncodeToString(digest[:]), json.RawMessage(payload), ed25519.Sign(secret, []byte(payload))}
	}
	sourceManifest := func(role, artifact string) string {
		if role == "candidate" {
			return fmt.Sprintf(`{"schema":1,"kind":"source-experiment","role":%q,"artifact_sha256":%q,"baseline_sha256":%q}`,
				role, strings.Repeat(artifact, 64), strings.Repeat("1", 64))
		}
		return fmt.Sprintf(`{"schema":1,"kind":"source-experiment","role":%q,"artifact_sha256":%q}`, role, strings.Repeat(artifact, 64))
	}
	baseline := manifest(sourceManifest("baseline", "1"))
	candidate := manifest(sourceManifest("candidate", "2"))
	tampered := manifest(sourceManifest("candidate", "3"))
	tampered.Signature = candidate.Signature
	anotherBaseline := manifest(sourceManifest("baseline", "4"))
	wrongBase := manifest(strings.Replace(sourceManifest("candidate", "5"), strings.Repeat("1", 64), strings.Repeat("4", 64), 1))
	releases := map[string]VerifiedRelease{baseline.ID: baseline, candidate.ID: candidate, tampered.ID: tampered,
		anotherBaseline.ID: anotherBaseline, wrongBase.ID: wrongBase}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+registryToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/code-releases/")
		release, ok := releases[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(release)
	}))
	defer registry.Close()

	var applies atomic.Int64
	metricsMeasuredAt := time.Now().UTC()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+driverToken || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/evolver-driver/traffic":
			var request struct {
				Transition DriverTransition `json:"transition"`
				Candidate  VerifiedRelease  `json:"candidate"`
				Baseline   VerifiedRelease  `json:"baseline"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil ||
				request.Candidate.ID != candidate.ID || request.Baseline.ID != baseline.ID ||
				request.Transition.OperationID != r.Header.Get("Idempotency-Key") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			applies.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"operation_id": request.Transition.OperationID, "phase": request.Transition.TargetPhase,
			})
		case "/v1/evolver-driver/health":
			var query HealthQuery
			if json.NewDecoder(r.Body).Decode(&query) != nil || query.Candidate != candidate.ID || query.Phase != shadow {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			samples := int64(162)
			_ = json.NewEncoder(w).Encode(DriverHealth{
				Candidate: query.Candidate, Phase: query.Phase, WindowStart: query.Since,
				ObservedAt: metricsMeasuredAt, Samples: &samples,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	driver, err := NewHTTPDriver(backend.URL, driverToken)
	if err != nil {
		t.Fatal(err)
	}
	verify, err := NewRegistryVerifier(registry.URL+"/v1/code-releases", registryToken, public)
	if err != nil {
		t.Fatal(err)
	}
	boot := func() http.Handler {
		provider, err := NewProvider(db, providerToken, driver, verify)
		if err != nil {
			t.Fatal(err)
		}
		if err := provider.Init(ctx, baseline.ID); err != nil {
			t.Fatal(err)
		}
		return provider.Handler()
	}
	handler := boot()
	send := func(body DriverTransition, expected int) {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/evolver/transitions", bytes.NewReader(encoded))
		req.Header.Set("Authorization", "Bearer "+providerToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", body.OperationID)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != expected {
			t.Fatalf("wanted %d, got %d: %s", expected, res.Code, res.Body.String())
		}
	}
	send(DriverTransition{1, "tampered", tampered.ID, baseline.ID, pending, shadow, 0}, 422)
	send(DriverTransition{1, "baseline-as-candidate", anotherBaseline.ID, baseline.ID, pending, shadow, 0}, 422)
	send(DriverTransition{1, "evaluated-against-other-baseline", wrongBase.ID, baseline.ID, pending, shadow, 0}, 422)
	send(DriverTransition{1, "wrong-expected", candidate.ID, baseline.ID, shadow, canary, 500}, 409)
	request := DriverTransition{1, "valid", candidate.ID, baseline.ID, pending, shadow, 0}
	send(request, 200)
	handler = boot()
	send(request, 200)
	send(DriverTransition{2, "valid", candidate.ID, baseline.ID, pending, shadow, 0}, 409)
	if got := applies.Load(); got != 1 {
		t.Fatalf("driver should only be invoked for verified non-replayed transitions, got %d", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/evolver/deployments/1/health?since="+metricsMeasuredAt.Add(-time.Minute).Format(time.RFC3339Nano), nil)
	req.Header.Set("Authorization", "Bearer "+providerToken)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	var result DriverHealth
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &result) != nil || result.Samples == nil || *result.Samples != 162 ||
		!result.ObservedAt.Equal(metricsMeasuredAt) {
		t.Fatalf("provider should return measurements from the driver, got %d: %s", res.Code, res.Body.String())
	}
}
