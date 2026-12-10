package controlplane

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
)

func (e engine) event(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ID   string `json:"event_id"`
		Type string `json:"type"`
	}
	if !decode(w, req, &body) {
		return
	}
	priorities := map[string]int16{
		"runtime_failure":        30,
		"performance_regression": 20,
		"capability_gap":         10,
		"defensive_review":       20,
	}
	priority, ok := priorities[body.Type]
	if !ok || !identifier.MatchString(body.ID) {
		http.Error(w, "invalid event type or ID", http.StatusBadRequest)
		return
	}
	id, err := e.enqueue(req.Context(), "event:"+body.Type+":"+body.ID, priority)
	if err != nil {
		dbError(w, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/v1/runs/%d", id))
	writeJSON(w, http.StatusAccepted, map[string]int64{"id": id})
}

func (e engine) cancel(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", http.StatusBadRequest)
		return
	}
	var changed int64
	err = e.db.QueryRow(req.Context(), `UPDATE evolution_run SET cancelled_at=COALESCE(cancelled_at,clock_timestamp())
        WHERE id=$1 AND completed_at IS NULL AND failed_at IS NULL RETURNING id`, id).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "run not found or already finished", http.StatusConflict)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"id": changed})
}

func (e engine) runs(w http.ResponseWriter, req *http.Request) {
	var report []byte
	err := e.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY r.id DESC),'[]'::jsonb)
        FROM (SELECT id,trigger_key AS trigger,priority,created_at,completed_at,cancelled_at,failed_at
              FROM evolution_run ORDER BY id DESC LIMIT 100) r`).Scan(&report)
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(report))
}
