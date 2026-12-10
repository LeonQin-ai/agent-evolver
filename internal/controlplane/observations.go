package controlplane

import (
	"encoding/json"
	"net/http"
	"time"
)

func (e engine) traceObservations(w http.ResponseWriter, r *http.Request) {
	end := time.Now().UTC()
	since := end.Add(-24 * time.Hour)
	if query := r.URL.Query(); len(query) != 0 {
		value := query["since"]
		if len(query) != 1 || len(value) != 1 {
			http.Error(w, "expected one since parameter", http.StatusBadRequest)
			return
		}
		var err error
		since, err = time.Parse(time.RFC3339, value[0])
		if err != nil || since.Before(end.Add(-30*24*time.Hour)) || since.After(end) {
			http.Error(w, "since must be an RFC3339 time from the last 30 days", http.StatusBadRequest)
			return
		}
	}
	var results []byte
	err := e.db.QueryRow(r.Context(), `WITH samples AS (
		SELECT metrics->>'stage' AS stage, succeeded, (metrics->>'elapsed_ms')::bigint AS elapsed,
			(metrics->>'tokens_in')::bigint AS tokens_in, (metrics->>'tokens_out')::bigint AS tokens_out
		FROM evolution_trace WHERE received_at>= $1 AND received_at<= $2 AND metrics IS NOT NULL
	), summary AS (
		SELECT stage,count(*) AS observed,count(*) FILTER (WHERE succeeded) AS succeeded,
			count(elapsed) AS latency_samples, percentile_disc(0.5) WITHIN GROUP(ORDER BY elapsed) AS p50_ms,
			percentile_disc(0.95) WITHIN GROUP(ORDER BY elapsed) AS p95_ms,
			percentile_disc(0.99) WITHIN GROUP(ORDER BY elapsed) AS p99_ms,
			count(tokens_in) AS tokens_in_samples,sum(tokens_in) AS tokens_in,
			count(tokens_out) AS tokens_out_samples,sum(tokens_out) AS tokens_out
		FROM samples GROUP BY stage
	) SELECT COALESCE(jsonb_agg(to_jsonb(summary) ORDER BY stage),'[]'::jsonb) FROM summary`, since, end).Scan(&results)
	if err != nil {
		dbError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		Since time.Time       `json:"since"`
		Until time.Time       `json:"until"`
		Stage json.RawMessage `json:"stages"`
	}{since.UTC(), end, results})
}
