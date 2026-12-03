package deployment

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"sync"
	"time"
)

type sample struct {
	revision int64
	at       time.Time
	latency  time.Duration
	failed   bool
}

const sampleCapacity = 2048

type sampleRing struct {
	values [sampleCapacity]sample
	cursor int
}

func (r *sampleRing) add(value sample) {
	r.values[r.cursor] = value
	r.cursor = (r.cursor + 1) % len(r.values)
}

func (r *sampleRing) window(revision int64, at time.Time) []sample {
	results := []sample{}
	for _, value := range r.values {
		if value.revision == revision && !value.at.Before(at) {
			results = append(results, value)
		}
	}
	return results
}

type measurements struct {
	mu             sync.Mutex
	candidateProbe sampleRing
	baselineProbe  sampleRing
	candidateLive  sampleRing
	baselineLive   sampleRing
}

func (m *measurements) add(candidate, probe bool, value sample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case candidate && probe:
		m.candidateProbe.add(value)
	case probe:
		m.baselineProbe.add(value)
	case candidate:
		m.candidateLive.add(value)
	default:
		m.baselineLive.add(value)
	}
}

type measurementStats struct {
	count        int64
	errorBPS     int64
	p95MS        int64
	latest       time.Time
	latestFailed bool
}

func stats(window []sample) measurementStats {
	var summary measurementStats
	var failures int64
	durations := make([]time.Duration, 0, len(window))
	for _, value := range window {
		summary.count++
		if value.at.After(summary.latest) {
			summary.latest = value.at
			summary.latestFailed = value.failed
		}
		if value.failed {
			failures++
		} else {
			durations = append(durations, value.latency)
		}
	}
	if summary.count > 0 {
		summary.errorBPS = (failures*10000 + summary.count - 1) / summary.count
	}
	if len(durations) > 0 {
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		point := durations[(95*len(durations)+99)/100-1]
		summary.p95MS = int64((point + time.Millisecond - 1) / time.Millisecond)
	}
	return summary
}

type measuredResponse struct {
	http.ResponseWriter
	record func(int)
	wrote  bool
}

func (w *measuredResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *measuredResponse) WriteHeader(code int) {
	if !w.wrote && code >= 200 {
		w.wrote = true
		w.record(code)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *measuredResponse) Write(data []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

// PublicHandler serves user traffic. Each request uses one committed routing
// revision and reaches only one origin, including when it changes state.
func (t *Traffic) PublicHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dbCtx, cancel := context.WithTimeout(r.Context(), time.Second)
		state, err := readTraffic(t.db.QueryRow(dbCtx, loadTraffic))
		cancel()
		if err != nil {
			http.Error(w, "traffic route unavailable", http.StatusServiceUnavailable)
			return
		}
		id := state.stableRelease
		if state.phase == canary {
			toCandidate, err := t.selectCanary(w, r)
			if err != nil {
				http.Error(w, "traffic bucket unavailable", http.StatusServiceUnavailable)
				return
			}
			if toCandidate {
				id = state.candidate
			}
		}
		origin, ok := t.origins[id]
		if !ok {
			http.Error(w, "configured release origin unavailable", http.StatusServiceUnavailable)
			return
		}
		started := time.Now()
		writer := &measuredResponse{ResponseWriter: w, record: func(code int) {
			t.measures.add(id == state.candidate, false, sample{
				revision: state.revision, at: time.Now(), latency: time.Since(started), failed: code >= 500,
			})
		}}
		origin.proxy.ServeHTTP(writer, r)
	})
}

// RunProbes repeatedly samples one operator-configured read-only endpoint on
// each origin. Shadow mode never copies requests from users.
func (t *Traffic) RunProbes(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		t.observe(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (t *Traffic) observe(ctx context.Context) {
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	state, err := readTraffic(t.db.QueryRow(call, loadTraffic))
	if err != nil || (state.phase != shadow && state.phase != canary && state.phase != stable) {
		return
	}
	var probes sync.WaitGroup
	probe := func(id string, candidate bool) {
		defer probes.Done()
		duration, err := t.probe(call, id)
		t.measures.add(candidate, true, sample{
			revision: state.revision, at: time.Now(), latency: duration, failed: err != nil,
		})
	}
	probes.Add(2)
	go probe(state.candidate, true)
	go probe(state.baseline, false)
	probes.Wait()
}

func (t *Traffic) healthReport(w http.ResponseWriter, r *http.Request) {
	var query HealthQuery
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	now := time.Now()
	if decoder.Decode(&query) != nil || decoder.Decode(new(any)) != io.EOF ||
		query.DeploymentID <= 0 || query.Since.IsZero() || query.Since.After(now.Add(5*time.Second)) {
		http.Error(w, "invalid measurement query", http.StatusBadRequest)
		return
	}
	state, err := readTraffic(t.db.QueryRow(r.Context(), loadTraffic))
	if err != nil {
		respond(w, r, 0, nil, err)
		return
	}
	if query.DeploymentID != state.deploymentID || query.Phase != state.phase ||
		query.Candidate != state.candidate || query.Baseline != state.baseline ||
		(state.phase != shadow && state.phase != canary && state.phase != stable) {
		respond(w, r, 0, nil, errConflict)
		return
	}
	start := maxTime(query.Since, now.Add(-time.Minute))
	t.measures.mu.Lock()
	candidateProbe := t.measures.candidateProbe.window(state.revision, start)
	baselineProbe := t.measures.baselineProbe.window(state.revision, start)
	candidateLive := t.measures.candidateLive.window(state.revision, start)
	baselineLive := t.measures.baselineLive.window(state.revision, start)
	t.measures.mu.Unlock()
	candidateProbeStats := stats(candidateProbe)
	candidateStats, baselineStats := candidateProbeStats, stats(baselineProbe)
	if state.phase == canary {
		candidateStats, baselineStats = stats(candidateLive), stats(baselineLive)
	}
	if state.phase == stable {
		live := stats(candidateLive)
		if live.count >= 20 {
			candidateStats.errorBPS = max(candidateStats.errorBPS, live.errorBPS)
		}
	}
	if baselineStats.count < 20 {
		baselineStats.p95MS = 0
	}
	var ready *bool
	if candidateProbeStats.latest.After(now.Add(-10 * time.Second)) {
		isReady := !candidateProbeStats.latestFailed
		ready = &isReady
	}
	observed := candidateProbeStats.latest
	result := DriverHealth{
		Candidate: state.candidate, Phase: state.phase, WindowStart: start, ObservedAt: observed,
		Readiness: ready, Samples: &candidateStats.count, ErrorBPS: &candidateStats.errorBPS,
		P95MS: &candidateStats.p95MS, BaselineP95MS: &baselineStats.p95MS,
	}
	render(w, http.StatusOK, result)
}

func maxTime(left, right time.Time) time.Time {
	if right.After(left) {
		return right
	}
	return left
}
