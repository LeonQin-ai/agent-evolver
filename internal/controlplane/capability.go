package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type discoveryResult struct {
	MinFailures   int `json:"min_failures"`
	Observations  int `json:"observations"`
	NetRecoveries int `json:"net_recoveries"`
}

type metaResult struct {
	MinFailures  int               `json:"min_failures"`
	Challenger   int               `json:"challenger"`
	Alternatives []discoveryResult `json:"alternatives"`
}

func compareDiscoveryPolicies(traces []trace, diagnoses map[string]int, baseline int) metaResult {
	result := metaResult{MinFailures: baseline, Challenger: baseline}
	var best int
	for _, min := range []int{2, 3, 5} {
		trial := discoveryResult{MinFailures: min}
		for _, row := range traces {
			if !strategyTraining(row.ID) || !row.TrustedEvidence || row.RetrySucceeded == nil || diagnoses[row.Category] < min {
				continue
			}
			trial.Observations++
			trial.NetRecoveries--
			if *row.RetrySucceeded {
				trial.NetRecoveries += 2
			}
		}
		result.Alternatives = append(result.Alternatives, trial)
		if min == baseline {
			best = trial.NetRecoveries
		}
	}
	for _, trial := range result.Alternatives {
		if trial.Observations >= 3 && trial.NetRecoveries > best {
			result.Challenger = trial.MinFailures
			best = trial.NetRecoveries
		}
	}
	return result
}

type capabilityBundle struct {
	Schema     int            `json:"schema"`
	Category   string         `json:"category"`
	Evaluation evaluation     `json:"evaluation"`
	Skill      string         `json:"skill_markdown"`
	Tool       toolDefinition `json:"tool"`
	Workflow   []string       `json:"workflow"`
	Prompt     string         `json:"prompt"`
}

type toolDefinition struct {
	Name       string   `json:"name"`
	Permission string   `json:"permission"`
	Inputs     []string `json:"required_inputs"`
	Output     string   `json:"output"`
}

type verifiedLesson struct {
	Category         string     `json:"category"`
	SourceTraces     []string   `json:"source_traces"`
	HistoricalResult evaluation `json:"historical_result"`
}

func newCapability(evidence evaluation) *capabilityBundle {
	return &capabilityBundle{
		Schema: 1, Category: evidence.Category, Evaluation: evidence,
		Skill:    "# Bounded retry\n\nInput: failure category, verified idempotency, and prior retry count.\nOutput: a retry decision.\nScope: the category recorded in this bundle.\nPermission: read-only decision. The originating caller retains execution permissions.\nReplay checks: sufficient holdout recovery, matching category, confirmed idempotency, and a maximum of one retry.",
		Tool:     toolDefinition{"retry_eligibility", "read_only", []string{"category", "idempotency_verified", "prior_retries"}, "retry_allowed"},
		Workflow: []string{"check_scope", "check_idempotency", "check_retry_budget", "return_decision"},
		Prompt:   "Check retry eligibility after a failure. Reuse the original authorization and parameters when the tool authorizes one retry.",
	}
}

type retryRequest struct {
	Category            string `json:"category"`
	IdempotencyVerified *bool  `json:"idempotency_verified"`
	PriorRetries        *int   `json:"prior_retries"`
}

func (r releaseRegistry) loadCapability(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (capabilityManifest, error) {
	var manifest capabilityManifest
	release, err := r.load(ctx, q, id)
	if err != nil {
		return manifest, err
	}
	err = json.Unmarshal(release.Manifest, &manifest)
	return manifest, err
}

func (m capabilityManifest) allowsBoundedRetry(category string) bool {
	return m.Kind == "bounded-retry" && m.MaxRetries == 1 && m.Evaluation.Category == category
}

func (r releaseRegistry) decideRetry(w http.ResponseWriter, req *http.Request) {
	var input retryRequest
	if !decode(w, req, &input) {
		return
	}
	if !identifier.MatchString(input.Category) || input.IdempotencyVerified == nil ||
		input.PriorRetries == nil || *input.PriorRetries < 0 {
		http.Error(w, "invalid retry evidence", http.StatusBadRequest)
		return
	}
	var active sql.NullString
	ctx := req.Context()
	if err := r.db.QueryRow(ctx, "SELECT release_id FROM capability_channel WHERE name='local'").Scan(&active); err != nil {
		dbError(w, err)
		return
	}
	allowed := false
	if active.Valid {
		manifest, err := r.loadCapability(ctx, r.db, active.String)
		if err != nil {
			dbError(w, err)
			return
		}
		allowed = manifest.allowsBoundedRetry(input.Category) && *input.IdempotencyVerified && *input.PriorRetries == 0
	}
	writeJSON(w, http.StatusOK, struct {
		Allowed   bool    `json:"retry_allowed"`
		ReleaseID *string `json:"release_id"`
	}{allowed, nullableString(active)})
}

func nullableString(value sql.NullString) *string {
	if value.Valid {
		return &value.String
	}
	return nil
}

func (e engine) lessons(w http.ResponseWriter, req *http.Request) {
	var data []byte
	err := e.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(l) ORDER BY l.run_id DESC), '[]'::jsonb)
		FROM (SELECT run_id,category,lesson FROM evolution_lesson WHERE proof_version=1 AND revoked_at IS NULL
			ORDER BY run_id DESC LIMIT 100) l`).Scan(&data)
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}

func (e engine) revokeLesson(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", http.StatusBadRequest)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if !decode(w, req, &body) {
		return
	}
	switch body.Reason {
	case "invalid_evidence", "superseded", "operator_review":
	default:
		http.Error(w, "invalid revocation reason", http.StatusBadRequest)
		return
	}
	var result struct {
		RunID  int64     `json:"run_id"`
		At     time.Time `json:"revoked_at"`
		Reason string    `json:"reason"`
	}
	err = e.db.QueryRow(req.Context(), `UPDATE evolution_lesson
		SET revoked_at=COALESCE(revoked_at,clock_timestamp()), revoke_reason=COALESCE(revoke_reason,$2)
		WHERE run_id=$1 RETURNING run_id,revoked_at,revoke_reason`, id, body.Reason).
		Scan(&result.RunID, &result.At, &result.Reason)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
