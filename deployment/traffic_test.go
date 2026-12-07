package deployment

import (
	"context"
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

func TestTrafficUsesRealOriginsAndRollsBack(t *testing.T) {
	db := testPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	manifest := func(role string, artifact rune) (string, VerifiedRelease) {
		sha := strings.Repeat(string(artifact), 64)
		data := fmt.Sprintf(`{"schema":1,"kind":"source-experiment","role":%q,"artifact_sha256":%q}`, role, sha)
		digest := tokenHash(data)
		return sha, VerifiedRelease{ID: hex.EncodeToString(digest[:]), Manifest: json.RawMessage(data)}
	}
	baseSHA, baseline := manifest("baseline", '1')
	candidateSHA, candidate := manifest("candidate", '2')
	origin := func(artifact, label string, writes *atomic.Int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ready" && r.Method == http.MethodGet {
				// The traffic report stores whole milliseconds. A deliberately
				// measurable probe remains nonzero even on a fast loopback.
				time.Sleep(3 * time.Millisecond)
				_ = json.NewEncoder(w).Encode(map[string]string{"artifact_sha256": artifact})
				return
			}
			if r.Method == http.MethodPost {
				writes.Add(1)
			}
			_, _ = fmt.Fprintln(w, label)
		}))
	}
	var baselineWrites, candidateWrites atomic.Int64
	baseBackend := origin(baseSHA, "baseline", &baselineWrites)
	defer baseBackend.Close()
	candidateBackend := origin(candidateSHA, "candidate", &candidateWrites)
	defer candidateBackend.Close()
	token := strings.Repeat("x", 32)
	boot := func() *Traffic {
		t.Helper()
		traffic, err := NewTraffic(db, token, "", []byte(strings.Repeat("z", 32)), map[string]StagedRelease{
			baseline.ID:  {baseBackend.URL, baseSHA, "/ready"},
			candidate.ID: {candidateBackend.URL, candidateSHA, "/ready"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := traffic.Init(ctx, baseline.ID); err != nil {
			t.Fatal(err)
		}
		return traffic
	}
	traffic := boot()
	driverAPI := func(path, key string, body any, expected int) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/evolver-driver/"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		res := httptest.NewRecorder()
		traffic.ControlHandler().ServeHTTP(res, req)
		if res.Code != expected {
			t.Fatalf("wanted %d, got %d: %s", expected, res.Code, res.Body.String())
		}
		return res
	}
	transition := func(key string, from, to phase, bps int, expected int) {
		t.Helper()
		driverAPI("traffic", key, map[string]any{
			"transition": DriverTransition{1, key, candidate.ID, baseline.ID, from, to, bps},
			"candidate":  candidate, "baseline": baseline,
		}, expected)
	}
	userTraffic := func(cookie string, label string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/message", strings.NewReader("user"))
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: stickyCookie, Value: cookie})
		}
		res := httptest.NewRecorder()
		traffic.PublicHandler().ServeHTTP(res, req)
		if res.Code != 200 || strings.TrimSpace(res.Body.String()) != label {
			t.Fatalf("wanted origin %s, got %d: %s", label, res.Code, res.Body.String())
		}
	}
	transition("shadow", pending, shadow, 0, 200)
	userTraffic("", "baseline")
	if baselineWrites.Load() != 1 || candidateWrites.Load() != 0 {
		t.Fatal("shadow must not mirror writes")
	}
	since := time.Now()
	for range 20 {
		traffic.observe(ctx)
	}
	probes := driverAPI("health", "", HealthQuery{1, candidate.ID, baseline.ID, shadow, since}, 200)
	var report DriverHealth
	if json.Unmarshal(probes.Body.Bytes(), &report) != nil || report.Readiness == nil || !*report.Readiness ||
		report.Samples == nil || *report.Samples != 20 || report.BaselineP95MS == nil || *report.BaselineP95MS <= 0 {
		t.Fatalf("expected readiness and measurements from actual probes, got %s", probes.Body.String())
	}
	transition("canary", shadow, canary, 500, 200)
	var chosen, other string
	for i := range 256 {
		seed := make([]byte, 16)
		seed[0] = byte(i)
		sum := traffic.stickyMAC(seed)
		value := hex.EncodeToString(append(seed, sum[:16]...))
		if bucket(sum) < 500 {
			chosen = value
		} else {
			other = value
		}
	}
	if chosen == "" || other == "" {
		t.Fatal("fixture needs one sticky ID in each bucket")
	}
	userTraffic(chosen, "candidate")
	userTraffic(chosen, "candidate")
	userTraffic(other, "baseline")
	traffic = boot()
	transition("canary", shadow, canary, 500, 200)
	userTraffic(chosen, "candidate")
	transition("same-key-conflict", shadow, canary, 500, 409)
	transition("stable", canary, stable, 10000, 200)
	userTraffic(other, "candidate")
	transition("rollback", stable, rolledBack, 0, 200)
	userTraffic(chosen, "baseline")
	if candidateWrites.Load() != 4 || baselineWrites.Load() != 3 {
		t.Fatalf("wrong write counts %d, %d", candidateWrites.Load(), baselineWrites.Load())
	}
}
