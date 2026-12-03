package deployment

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed provider.sql
var providerSchema string

const providerLockID = 937614387

// DriverTransition describes a requested compare-and-set traffic change.
type DriverTransition = platformTransition

// DriverHealth is a measured window for one deployed candidate and phase.
type DriverHealth = health

// HealthQuery identifies the measurements required from the traffic backend.
type HealthQuery struct {
	DeploymentID int64     `json:"deployment_id"`
	Candidate    string    `json:"candidate"`
	Baseline     string    `json:"baseline"`
	Phase        phase     `json:"phase"`
	Since        time.Time `json:"since"`
}

// Driver applies durable, idempotent traffic changes and reports measured health.
// Apply must replay its acknowledgement when the same operation arrives again.
type Driver interface {
	Apply(context.Context, DriverTransition, VerifiedRelease, VerifiedRelease) error
	Health(context.Context, HealthQuery) (DriverHealth, error)
}

// Provider implements the controller's upstream protocol for one live channel.
type Provider struct {
	db     *pgxpool.Pool
	driver Driver
	verify func(context.Context, string) (VerifiedRelease, error)
	auth   [32]byte
}

func NewProvider(db *pgxpool.Pool, token string, driver Driver, verify func(context.Context, string) (VerifiedRelease, error)) (*Provider, error) {
	if db == nil || len(token) < 32 || driver == nil || verify == nil {
		return nil, errors.New("provider requires PostgreSQL, a traffic driver, a release verifier and a provider token")
	}
	return &Provider{db, driver, verify, tokenHash("Bearer " + token)}, nil
}

// Init records the service's already deployed stable release on first run.
func (p *Provider) Init(ctx context.Context, stableRelease string) error {
	if !releaseID.MatchString(stableRelease) {
		return errors.New("provider bootstrap requires the current stable release SHA-256 ID")
	}
	return pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", providerLockID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, providerSchema, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
		var existing string
		err := tx.QueryRow(ctx, "SELECT stable_release FROM evolver_provider_channel WHERE name='production'").Scan(&existing)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := p.verify(ctx, stableRelease); err != nil {
			return fmt.Errorf("verify bootstrap release: %w", err)
		}
		_, err = tx.Exec(ctx, "INSERT INTO evolver_provider_channel(name,stable_release,phase) VALUES('production',$1,'pending')", stableRelease)
		return err
	})
}

func (p *Provider) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/evolver/transitions", p.transition)
	mux.HandleFunc("GET /v1/evolver/deployments/{id}/health", p.health)
	handler := http.TimeoutHandler(mux, 12*time.Second, "provider request deadline exceeded")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received := tokenHash(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(received[:], p.auth[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "provider authorization required", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

type providerChannel struct {
	stableRelease string
	deploymentID  int64
	candidate     string
	baseline      string
	phase         phase
}

func readProviderChannel(row pgx.Row) (providerChannel, error) {
	var channel providerChannel
	err := row.Scan(&channel.stableRelease, &channel.deploymentID, &channel.candidate, &channel.baseline, &channel.phase)
	return channel, err
}

const loadChannel = `SELECT stable_release,COALESCE(deployment_id,0),COALESCE(candidate,''),COALESCE(baseline,''),phase
	FROM evolver_provider_channel WHERE name='production'`

func validateChange(request DriverTransition) bool {
	switch request.TargetPhase {
	case shadow:
		return request.ExpectedPhase == pending && request.UserTrafficBPS == 0
	case canary:
		return request.ExpectedPhase == shadow && request.UserTrafficBPS == 500
	case stable:
		return request.ExpectedPhase == canary && request.UserTrafficBPS == 10000
	case rolledBack:
		return (request.ExpectedPhase == shadow || request.ExpectedPhase == canary || request.ExpectedPhase == stable) &&
			request.UserTrafficBPS == 0
	}
	return false
}

func (p *Provider) transition(w http.ResponseWriter, r *http.Request) {
	var request DriverTransition
	key, ok := decodeCommand(w, r, &request)
	if !ok {
		return
	}
	if request.DeploymentID <= 0 || request.OperationID != key ||
		!releaseID.MatchString(request.Candidate) || !releaseID.MatchString(request.Baseline) ||
		request.Candidate == request.Baseline || !validateChange(request) {
		http.Error(w, "invalid rollout transition", http.StatusBadRequest)
		return
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		respond(w, r, 0, nil, err)
		return
	}
	sum := tokenHash(string(encoded))
	hash := hex.EncodeToString(sum[:])
	ctx := r.Context()
	err = pgx.BeginFunc(ctx, p.db, func(tx pgx.Tx) error {
		var acquired bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", providerLockID).Scan(&acquired); err != nil {
			return err
		}
		if !acquired {
			return errBusy
		}
		var receipt string
		err := tx.QueryRow(ctx, "SELECT payload_hash FROM evolver_provider_receipt WHERE operation_id=$1", key).Scan(&receipt)
		if err == nil {
			if receipt != hash {
				return errConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		channel, err := readProviderChannel(tx.QueryRow(ctx, loadChannel))
		if err != nil {
			return err
		}
		if request.TargetPhase == shadow {
			if channel.stableRelease != request.Baseline || request.DeploymentID <= channel.deploymentID ||
				(channel.phase != pending && channel.phase != stable && channel.phase != rolledBack) {
				return errConflict
			}
		} else if request.DeploymentID != channel.deploymentID || request.ExpectedPhase != channel.phase ||
			request.Candidate != channel.candidate || request.Baseline != channel.baseline {
			return errConflict
		}
		baseline, err := p.verify(ctx, request.Baseline)
		if err != nil {
			return fmt.Errorf("%w: baseline", errUnverified)
		}
		var candidate VerifiedRelease
		if request.TargetPhase != rolledBack {
			candidate, err = p.verify(ctx, request.Candidate)
			if err != nil {
				return fmt.Errorf("%w: candidate", errUnverified)
			}
			var record struct {
				Kind           string `json:"kind"`
				Role           string `json:"role"`
				BaselineSHA256 string `json:"baseline_sha256"`
			}
			if err := json.Unmarshal(candidate.Manifest, &record); err != nil ||
				(record.Kind == "source-experiment" && record.Role != "candidate") {
				return fmt.Errorf("%w: candidate role", errUnverified)
			}
			if record.Kind == "source-experiment" {
				var prior struct {
					Kind           string `json:"kind"`
					ArtifactSHA256 string `json:"artifact_sha256"`
				}
				if err := json.Unmarshal(baseline.Manifest, &prior); err != nil ||
					prior.Kind != record.Kind || !releaseID.MatchString(record.BaselineSHA256) ||
					record.BaselineSHA256 != prior.ArtifactSHA256 {
					return fmt.Errorf("%w: candidate was evaluated against a different source baseline", errUnverified)
				}
			}
		}
		if err := p.driver.Apply(ctx, request, candidate, baseline); err != nil {
			return fmt.Errorf("apply traffic transition: %w", err)
		}
		stableRelease := channel.stableRelease
		if request.TargetPhase == stable {
			stableRelease = request.Candidate
		} else if request.TargetPhase == rolledBack {
			stableRelease = request.Baseline
		}
		if _, err := tx.Exec(ctx, `UPDATE evolver_provider_channel SET
			stable_release=$1,deployment_id=$2,candidate=$3,baseline=$4,phase=$5 WHERE name='production'`,
			stableRelease, request.DeploymentID, request.Candidate, request.Baseline, request.TargetPhase); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO evolver_provider_receipt(operation_id,payload_hash,phase) VALUES($1,$2,$3)", key, hash, request.TargetPhase)
		return err
	})
	respond(w, r, http.StatusOK, map[string]any{"operation_id": key, "phase": request.TargetPhase}, err)
}

func (p *Provider) health(w http.ResponseWriter, r *http.Request) {
	id, ok := parseID(w, r)
	if !ok {
		return
	}
	since, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("since"))
	if err != nil || since.After(time.Now().Add(5*time.Second)) {
		http.Error(w, "valid measurement window start required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	channel, err := readProviderChannel(p.db.QueryRow(ctx, loadChannel))
	if err != nil {
		respond(w, r, 0, nil, err)
		return
	}
	if channel.deploymentID != id || channel.phase == pending || channel.phase == rolledBack {
		respond(w, r, 0, nil, pgx.ErrNoRows)
		return
	}
	result, err := p.driver.Health(ctx, HealthQuery{id, channel.candidate, channel.baseline, channel.phase, since})
	if err == nil && (result.Candidate != channel.candidate || result.Phase != channel.phase) {
		err = errors.New("traffic backend returned health for another rollout")
	}
	respond(w, r, http.StatusOK, result, err)
}
