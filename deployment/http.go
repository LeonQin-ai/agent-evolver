package deployment

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	releaseID       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	requestKey      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$`)
	errConflict     = errors.New("deployment state or idempotency conflict")
	errUnverified   = errors.New("signed release could not be verified")
	errAutoDisabled = errors.New("automatic promotion is not enabled on this controller")
)

func tokenHash(value string) [32]byte {
	return sha256.Sum256([]byte(value))
}

func (c *Controller) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		presented := tokenHash(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(c.operator[:], presented[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "release operator authorization required", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func decodeCommand(w http.ResponseWriter, r *http.Request, target any) (string, bool) {
	key := r.Header.Get("Idempotency-Key")
	if !requestKey.MatchString(key) {
		http.Error(w, "valid Idempotency-Key required", http.StatusBadRequest)
		return "", false
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return "", false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return "", false
	}
	return key, true
}

func render(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("deployment response: %v", err)
	}
}

func respond(w http.ResponseWriter, r *http.Request, status int, value any, err error) {
	switch {
	case errors.Is(err, errConflict):
		http.Error(w, errConflict.Error(), http.StatusConflict)
	case errors.Is(err, errAutoDisabled):
		http.Error(w, errAutoDisabled.Error(), http.StatusConflict)
	case errors.Is(err, errUnverified):
		http.Error(w, errUnverified.Error(), http.StatusUnprocessableEntity)
	case errors.Is(err, pgx.ErrNoRows):
		http.NotFound(w, r)
	case err != nil:
		log.Printf("deployment request: %v", err)
		http.Error(w, "deployment operation unavailable", http.StatusServiceUnavailable)
	default:
		render(w, status, value)
	}
}

func (c *Controller) command(ctx context.Context, key, payload string, apply func(pgx.Tx) (rollout, error)) (rollout, error) {
	digest := tokenHash(payload)
	hash := hex.EncodeToString(digest[:])
	var out rollout
	err := c.transaction(ctx, func(tx pgx.Tx) error {
		var existingHash string
		var id int64
		err := tx.QueryRow(ctx, "SELECT payload_hash,deployment_id FROM evolver_deployment_request WHERE request_key=$1", key).
			Scan(&existingHash, &id)
		if err == nil {
			if existingHash != hash {
				return errConflict
			}
			out, err = readRollout(tx.QueryRow(ctx, "SELECT "+columns+" FROM evolver_deployment WHERE id=$1", id))
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out, err = apply(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO evolver_deployment_request(request_key,payload_hash,deployment_id) VALUES($1,$2,$3)", key, hash, out.ID)
		return err
	})
	return out, err
}

func (c *Controller) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Candidate   string `json:"candidate"`
		Baseline    string `json:"baseline"`
		AutoPromote bool   `json:"auto_promote"`
	}
	key, ok := decodeCommand(w, r, &body)
	if !ok {
		return
	}
	if !releaseID.MatchString(body.Candidate) || !releaseID.MatchString(body.Baseline) || body.Candidate == body.Baseline {
		http.Error(w, "distinct candidate and baseline release IDs required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	payload := "create:" + body.Candidate + ":" + body.Baseline
	if body.AutoPromote {
		payload += ":auto"
	}
	out, err := c.command(ctx, key, payload, func(tx pgx.Tx) (rollout, error) {
		var shadowDwell, canaryDwell int64
		if body.AutoPromote {
			if c.automatic.ShadowDwell == 0 {
				return rollout{}, errAutoDisabled
			}
			shadowDwell = int64(c.automatic.ShadowDwell / time.Second)
			canaryDwell = int64(c.automatic.CanaryDwell / time.Second)
		}
		current, err := readRollout(tx.QueryRow(ctx, "SELECT "+columns+" FROM evolver_deployment WHERE current"))
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return current, err
		case current.Phase != current.Target:
			return current, errConflict
		case current.Phase == stable && current.Gate == "healthy" && current.CheckedAt != nil &&
			c.clock().Sub(*current.CheckedAt) <= 2*probeInterval && body.Baseline == current.Candidate:
		case current.Phase == rolledBack && body.Baseline == current.Baseline:
		default:
			return current, errConflict
		}
		if err := c.verifyRelease(ctx, body.Candidate); err != nil {
			return current, err
		}
		if err := c.verifyRelease(ctx, body.Baseline); err != nil {
			return current, err
		}
		if _, err := tx.Exec(ctx, "UPDATE evolver_deployment SET current=false,version=version+1 WHERE current"); err != nil {
			return current, err
		}
		result, err := readRollout(tx.QueryRow(ctx, `INSERT INTO evolver_deployment(candidate,baseline,phase,target,shadow_dwell_seconds,canary_dwell_seconds)
			VALUES($1,$2,'pending','shadow',$3,$4) RETURNING `+columns, body.Candidate, body.Baseline, shadowDwell, canaryDwell))
		if err != nil {
			return result, err
		}
		return result, audit(ctx, tx, result.ID, result.Version, "created", "shadow requested")
	})
	if err == nil {
		w.Header().Set("Location", fmt.Sprintf("/v1/deployments/%d", out.ID))
	}
	respond(w, r, http.StatusAccepted, out, err)
}

func parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid deployment ID", http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

func (c *Controller) read(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	out, err := readRollout(c.db.QueryRow(r.Context(), "SELECT "+columns+" FROM evolver_deployment WHERE id=$1", id))
	respond(w, r, http.StatusOK, out, err)
}

func (c *Controller) events(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	var report []byte
	err := c.db.QueryRow(r.Context(), `SELECT COALESCE((SELECT jsonb_agg(to_jsonb(e) ORDER BY e.id DESC)
		FROM (SELECT * FROM evolver_deployment_event WHERE deployment_id=$1 ORDER BY id DESC LIMIT 100) e), '[]'::jsonb)
		FROM evolver_deployment WHERE id=$1`, id).Scan(&report)
	respond(w, r, http.StatusOK, json.RawMessage(report), err)
}

func (c *Controller) change(rollback bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseID(w, r)
		if !ok {
			return
		}
		var body struct {
			ExpectedVersion int64 `json:"expected_version"`
		}
		key, ok := decodeCommand(w, r, &body)
		if !ok {
			return
		}
		if body.ExpectedVersion <= 0 {
			http.Error(w, "valid expected_version required", http.StatusBadRequest)
			return
		}
		action := "advance"
		if rollback {
			action = "operator_rollback"
		}
		ctx := r.Context()
		payload := fmt.Sprintf("%s:%d:%d", action, id, body.ExpectedVersion)
		out, err := c.command(ctx, key, payload, func(tx pgx.Tx) (rollout, error) {
			rec, err := readRollout(tx.QueryRow(ctx, "SELECT "+columns+" FROM evolver_deployment WHERE id=$1", id))
			if err != nil {
				return rec, err
			}
			if !rec.Current || rec.Version != body.ExpectedVersion || rec.Phase != rec.Target || rec.Phase == rolledBack {
				return rec, errConflict
			}
			target := rolledBack
			if !rollback {
				if rec.Gate != "healthy" || rec.CheckedAt == nil || c.clock().Sub(*rec.CheckedAt) > 30*time.Second {
					return rec, errConflict
				}
				switch rec.Phase {
				case shadow:
					target = canary
				case canary:
					target = stable
				default:
					return rec, errConflict
				}
			}
			out, err := readRollout(tx.QueryRow(ctx, `UPDATE evolver_deployment SET target=$2,version=version+1,
				next_probe_at=now(),updated_at=now() WHERE id=$1 RETURNING `+columns, id, target))
			if err != nil {
				return out, err
			}
			return out, audit(ctx, tx, id, out.Version, action, string(out.Target))
		})
		respond(w, r, http.StatusAccepted, out, err)
	}
}
