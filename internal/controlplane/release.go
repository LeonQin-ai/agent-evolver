package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"
)

type releaseRegistry struct {
	engine
	key ed25519.PrivateKey
}

type capabilityManifest struct {
	Schema     int               `json:"schema"`
	RunID      int64             `json:"run_id"`
	Kind       string            `json:"kind"`
	MaxRetries int               `json:"max_retries"`
	Evaluation evaluation        `json:"evaluation"`
	Capability *capabilityBundle `json:"capability,omitempty"`
}

type signedRelease struct {
	ID        string          `json:"id"`
	Manifest  json.RawMessage `json:"manifest"`
	Signature []byte          `json:"signature"`
	PublicKey []byte          `json:"public_key"`
}

func releaseKey(seed string) (ed25519.PrivateKey, error) {
	if seed == "" {
		return nil, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(seed)
	if err != nil || len(decoded) != ed25519.SeedSize {
		return nil, errors.New("EVOLVER_RELEASE_SEED requires a base64 Ed25519 seed (32 bytes)")
	}
	return ed25519.NewKeyFromSeed(decoded), nil
}

func authorizedOperator(token string, next http.HandlerFunc, alternatives ...string) http.HandlerFunc {
	var hashes [][sha256.Size]byte
	for _, value := range append([]string{token}, alternatives...) {
		if value != "" {
			hashes = append(hashes, sha256.Sum256([]byte("Bearer "+value)))
		}
	}
	return func(w http.ResponseWriter, req *http.Request) {
		presented := sha256.Sum256([]byte(req.Header.Get("Authorization")))
		match := 0
		for _, expected := range hashes {
			match |= subtle.ConstantTimeCompare(presented[:], expected[:])
		}
		if match != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "operator authorization required", http.StatusUnauthorized)
			return
		}
		next(w, req)
	}
}

func (r releaseRegistry) register(mux *http.ServeMux, token string) {
	operator := func(handler http.HandlerFunc) http.HandlerFunc { return authorizedOperator(token, handler) }
	mux.HandleFunc("POST /v1/runs/{id}/release", operator(r.create))
	mux.HandleFunc("GET /v1/releases/{id}", r.read)
	mux.HandleFunc("GET /v1/releases/active", r.active)
	mux.HandleFunc("GET /v1/releases/events", operator(r.events))
	mux.HandleFunc("GET /v1/releases/health", operator(r.healthReviews))
	mux.HandleFunc("POST /v1/releases/activate", operator(r.switchChannel(false)))
	mux.HandleFunc("POST /v1/releases/rollback", operator(r.switchChannel(true)))
	mux.HandleFunc("POST /v1/capabilities/retry-eligibility", r.decideRetry)
}

func (r releaseRegistry) healthReviews(w http.ResponseWriter, req *http.Request) {
	var data []byte
	err := r.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.run_id DESC),'[]'::jsonb)
		FROM (SELECT run_id,release_id,observed,recovered,action,reviewed_at
		FROM capability_health_review ORDER BY run_id DESC LIMIT 100) x`).Scan(&data)
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}

func (r releaseRegistry) events(w http.ResponseWriter, req *http.Request) {
	var report []byte
	err := r.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(to_jsonb(e) ORDER BY e.id DESC), '[]'::jsonb)
		FROM (SELECT * FROM capability_channel_event ORDER BY id DESC LIMIT 100) e`).Scan(&report)
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(report))
}

func releaseHash(manifest []byte) string { return fmt.Sprintf("%x", sha256.Sum256(manifest)) }

func (r releaseRegistry) create(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", 400)
		return
	}
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if !decode(w, req, &body) {
		return
	}
	if !body.Confirm {
		http.Error(w, "confirm must be true", 400)
		return
	}
	ctx := req.Context()
	var data, snapshot []byte
	err = r.db.QueryRow(ctx, `SELECT t.result,c.result FROM evolution_task t
		JOIN evolution_task c ON c.run_id=t.run_id AND c.name='collect'
		JOIN evolution_run r ON r.id=t.run_id
		WHERE t.run_id=$1 AND t.name='select' AND r.completed_at IS NOT NULL`, id).Scan(&data, &snapshot)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "completed run required", 409)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	var selected selection
	if err := json.Unmarshal(data, &selected); err != nil {
		dbError(w, err)
		return
	}
	if selected.Candidate == nil {
		http.Error(w, "run has no selected candidate", 409)
		return
	}
	var evidence []trace
	if err := json.Unmarshal(snapshot, &evidence); err != nil {
		dbError(w, err)
		return
	}
	observed, _ := replayEvaluation(evidence, selected.Candidate.Category)
	if !observed.qualified() || observed != *selected.Candidate {
		http.Error(w, "candidate lacks authenticated holdout evidence", http.StatusConflict)
		return
	}
	hash, err := storeCapability(ctx, r.db, r.key, id, *selected.Candidate)
	if err != nil {
		dbError(w, err)
		return
	}
	r.respond(w, req, hash)
}

func storeCapability(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, key ed25519.PrivateKey, runID int64, selected evaluation) (string, error) {
	manifest, err := json.Marshal(capabilityManifest{1, runID, "bounded-retry", 1, selected, newCapability(selected)})
	if err != nil {
		return "", err
	}
	var hash string
	err = q.QueryRow(ctx, `INSERT INTO capability_release(id,run_id,manifest,signature) VALUES($1,$2,$3,$4)
		ON CONFLICT (run_id) DO NOTHING RETURNING id`, releaseHash(manifest), runID, manifest, ed25519.Sign(key, manifest)).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, "SELECT id FROM capability_release WHERE run_id=$1", runID).Scan(&hash)
	}
	return hash, err
}

func (r releaseRegistry) load(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (signedRelease, error) {
	var out signedRelease
	out.ID = id
	pub := r.key.Public().(ed25519.PublicKey)
	out.PublicKey = pub
	err := q.QueryRow(ctx, "SELECT manifest,signature FROM capability_release WHERE id=$1", id).Scan((*[]byte)(&out.Manifest), &out.Signature)
	if err != nil {
		return out, err
	}
	if releaseHash(out.Manifest) != id || !ed25519.Verify(pub, out.Manifest, out.Signature) {
		return out, errors.New("release signature or content hash invalid")
	}
	return out, nil
}

func (r releaseRegistry) read(w http.ResponseWriter, req *http.Request) {
	r.respond(w, req, req.PathValue("id"))
}

func (r releaseRegistry) respond(w http.ResponseWriter, req *http.Request, id string) {
	release, err := r.load(req.Context(), r.db, id)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, req)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, 200, release)
}

func (r releaseRegistry) active(w http.ResponseWriter, req *http.Request) {
	var id sql.NullString
	if err := r.db.QueryRow(req.Context(), "SELECT release_id FROM capability_channel WHERE name='local'").Scan(&id); err != nil {
		dbError(w, err)
		return
	}
	if !id.Valid {
		writeJSON(w, 200, map[string]any{"active": nil})
		return
	}
	r.respond(w, req, id.String)
}

var errReleaseConflict = errors.New("release channel changed or no rollback target")
var errReleaseTarget = errors.New("release target does not exist")

func (r releaseRegistry) switchChannel(rollback bool) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Expected *string `json:"expected"`
			Target   string  `json:"target"`
		}
		if !decode(w, req, &body) {
			return
		}
		if body.Expected == nil || (rollback && body.Target != "") || (!rollback && body.Target == "") {
			http.Error(w, "expected is required, target is only used for activation", 400)
			return
		}
		var next sql.NullString
		err := pgx.BeginFunc(req.Context(), r.db, func(tx pgx.Tx) error {
			ctx := req.Context()
			var current sql.NullString
			if err := tx.QueryRow(ctx, "SELECT release_id FROM capability_channel WHERE name='local' FOR UPDATE").Scan(&current); err != nil {
				return err
			}
			if current.String != *body.Expected {
				return errReleaseConflict
			}
			action := "activate"
			next = sql.NullString{String: body.Target, Valid: true}
			if rollback {
				action = "rollback"
				err := tx.QueryRow(ctx, `SELECT previous_release FROM capability_channel_event
                    WHERE action='activate' AND next_release IS NOT DISTINCT FROM $1 ORDER BY id DESC LIMIT 1`, current).Scan(&next)
				if errors.Is(err, pgx.ErrNoRows) {
					return errReleaseConflict
				}
				if err != nil {
					return err
				}
			}
			if current == next {
				return nil
			}
			if next.Valid {
				if _, err := r.load(ctx, tx, next.String); errors.Is(err, pgx.ErrNoRows) {
					return errReleaseTarget
				} else if err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, "UPDATE capability_channel SET release_id=$1 WHERE name='local'", next); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO capability_channel_event(previous_release,next_release,action) VALUES($1,$2,$3)", current, next, action)
			return err
		})
		switch {
		case errors.Is(err, errReleaseConflict):
			http.Error(w, err.Error(), 409)
		case errors.Is(err, errReleaseTarget):
			http.Error(w, err.Error(), 404)
		case err != nil:
			dbError(w, err)
		case next.Valid:
			writeJSON(w, 200, map[string]any{"active": next.String})
		default:
			writeJSON(w, 200, map[string]any{"active": nil})
		}
	}
}
