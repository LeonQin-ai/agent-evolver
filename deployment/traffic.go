package deployment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed traffic.sql
var trafficSchema string

const (
	trafficLockID = 937614388
	stickyCookie  = "evolver_bucket"
)

// StagedRelease identifies an immutable deployed origin. The probe is a
// read-only GET that attests the SHA-256 identity of that origin.
type StagedRelease struct {
	URL            string `json:"url"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	ProbePath      string `json:"probe_path"`
}

type stagedOrigin struct {
	artifact string
	probe    *url.URL
	proxy    *httputil.ReverseProxy
}

// Traffic routes real requests to pre-staged release origins.
type Traffic struct {
	db          *pgxpool.Pool
	origins     map[string]stagedOrigin
	probeClient *http.Client
	probeToken  string
	buildKey    ed25519.PublicKey
	sticky      []byte
	auth        [32]byte
	measures    measurements
}

func NewTraffic(db *pgxpool.Pool, token, probeToken string, seed []byte, releases map[string]StagedRelease) (*Traffic, error) {
	return NewTrafficWithBuildKey(db, token, probeToken, seed, releases, nil)
}

// NewTrafficWithBuildKey requires builder-signed readiness for source releases when the key is pinned.
func NewTrafficWithBuildKey(db *pgxpool.Pool, token, probeToken string, seed []byte, releases map[string]StagedRelease, buildKey ed25519.PublicKey) (*Traffic, error) {
	if db == nil || len(token) < 32 || len(seed) < 32 || len(releases) < 1 {
		return nil, errors.New("traffic requires PostgreSQL, a driver token, a sticky seed and staged release origins")
	}
	if len(buildKey) != 0 && len(buildKey) != ed25519.PublicKeySize {
		return nil, errors.New("traffic builder key must be an Ed25519 public key")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	origins := make(map[string]stagedOrigin, len(releases))
	for id, release := range releases {
		if !releaseID.MatchString(id) || !releaseID.MatchString(release.ArtifactSHA256) {
			return nil, errors.New("invalid staged release ID or artifact digest")
		}
		client, err := newAPIClient(release.URL, "", false)
		if err != nil {
			return nil, err
		}
		probe, err := url.Parse(release.ProbePath)
		if err != nil || !strings.HasPrefix(probe.Path, "/") || probe.IsAbs() || probe.Host != "" ||
			probe.User != nil || probe.Fragment != "" || probe.RawQuery != "" || strings.HasPrefix(release.ProbePath, "//") {
			return nil, errors.New("staged release probe must be an absolute HTTP path without query")
		}
		probeURL := client.url.ResolveReference(probe)
		target := client.url
		reverse := &httputil.ReverseProxy{
			Transport: transport,
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				r.SetXForwarded()
				r.Out.Header.Del("Cookie")
				for _, cookie := range r.In.Cookies() {
					if cookie.Name != stickyCookie {
						r.Out.AddCookie(cookie)
					}
				}
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "release origin unavailable", http.StatusBadGateway)
			},
		}
		origins[id] = stagedOrigin{release.ArtifactSHA256, probeURL, reverse}
	}
	return &Traffic{
		db: db, origins: origins, sticky: append([]byte(nil), seed...),
		auth: tokenHash("Bearer " + token), probeToken: probeToken, buildKey: bytes.Clone(buildKey),
		probeClient: &http.Client{
			Timeout: 2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

type liveState struct {
	providerChannel
	revision int64
}

const loadTraffic = `SELECT stable_release,deployment_id,candidate,baseline,phase,revision
	FROM evolver_traffic_channel WHERE name='production'`

func readTraffic(row pgx.Row) (liveState, error) {
	var state liveState
	err := row.Scan(&state.stableRelease, &state.deploymentID, &state.candidate, &state.baseline, &state.phase, &state.revision)
	return state, err
}

func (t *Traffic) Init(ctx context.Context, initialStable string) error {
	if _, ok := t.origins[initialStable]; !ok {
		return errors.New("initial stable release is absent from staged origins")
	}
	return pgx.BeginFunc(ctx, t.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", trafficLockID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, trafficSchema, pgx.QueryExecModeSimpleProtocol); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO evolver_traffic_channel(name,stable_release,phase)
			VALUES('production',$1,'pending') ON CONFLICT DO NOTHING`, initialStable); err != nil {
			return err
		}
		state, err := readTraffic(tx.QueryRow(ctx, loadTraffic))
		if err != nil {
			return err
		}
		if _, err := t.probe(ctx, state.stableRelease); err != nil {
			return fmt.Errorf("active stable origin readiness: %w", err)
		}
		return nil
	})
}

func (t *Traffic) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/evolver-driver/traffic", t.apply)
	mux.HandleFunc("POST /v1/evolver-driver/health", t.healthReport)
	bounded := http.TimeoutHandler(mux, 4*time.Second, "traffic control request timed out")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		presented := tokenHash(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(presented[:], t.auth[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "traffic control authorization required", http.StatusUnauthorized)
			return
		}
		bounded.ServeHTTP(w, r)
	})
}

func (t *Traffic) apply(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Transition DriverTransition `json:"transition"`
		Candidate  VerifiedRelease  `json:"candidate"`
		Baseline   VerifiedRelease  `json:"baseline"`
	}
	key, ok := decodeCommand(w, r, &payload)
	if !ok {
		return
	}
	change := payload.Transition
	if change.DeploymentID <= 0 || change.OperationID != key || change.Baseline == change.Candidate ||
		!releaseID.MatchString(change.Baseline) || !releaseID.MatchString(change.Candidate) || !validateChange(change) {
		http.Error(w, "invalid traffic transition", http.StatusBadRequest)
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		respond(w, r, 0, nil, err)
		return
	}
	digest := tokenHash(string(raw))
	fingerprint := hex.EncodeToString(digest[:])
	ctx := r.Context()
	err = pgx.BeginFunc(ctx, t.db, func(tx pgx.Tx) error {
		var acquired bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", trafficLockID).Scan(&acquired); err != nil {
			return err
		}
		if !acquired {
			return errBusy
		}
		var storedFingerprint string
		err := tx.QueryRow(ctx, "SELECT payload_hash FROM evolver_traffic_receipt WHERE operation_id=$1", key).Scan(&storedFingerprint)
		if err == nil {
			if storedFingerprint != fingerprint {
				return errConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		state, err := readTraffic(tx.QueryRow(ctx, loadTraffic))
		if err != nil {
			return err
		}
		if change.TargetPhase == shadow {
			if state.stableRelease != change.Baseline || change.DeploymentID <= state.deploymentID ||
				(state.phase != pending && state.phase != stable && state.phase != rolledBack) {
				return errConflict
			}
		} else if change.DeploymentID != state.deploymentID || change.ExpectedPhase != state.phase ||
			change.Candidate != state.candidate || change.Baseline != state.baseline {
			return errConflict
		}
		if err := t.matchesOrigin(change.Baseline, payload.Baseline); err != nil {
			return err
		}
		if change.TargetPhase != rolledBack {
			if err := t.matchesOrigin(change.Candidate, payload.Candidate); err != nil {
				return err
			}
		}
		verifyID := change.Candidate
		if change.TargetPhase == rolledBack {
			verifyID = change.Baseline
		}
		if _, err := t.probe(ctx, verifyID); err != nil {
			return fmt.Errorf("new traffic target is not ready: %w", err)
		}
		stableID := state.stableRelease
		if change.TargetPhase == stable {
			stableID = change.Candidate
		} else if change.TargetPhase == rolledBack {
			stableID = change.Baseline
		}
		if _, err := tx.Exec(ctx, `UPDATE evolver_traffic_channel SET
			stable_release=$1,deployment_id=$2,candidate=$3,baseline=$4,phase=$5,revision=revision+1
			WHERE name='production'`, stableID, change.DeploymentID, change.Candidate, change.Baseline, change.TargetPhase); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO evolver_traffic_receipt(operation_id,payload_hash,phase) VALUES($1,$2,$3)", key, fingerprint, change.TargetPhase)
		return err
	})
	respond(w, r, http.StatusOK, map[string]any{"operation_id": key, "phase": change.TargetPhase}, err)
}

func (t *Traffic) matchesOrigin(id string, release VerifiedRelease) error {
	origin, ok := t.origins[id]
	digest := tokenHash(string(release.Manifest))
	if !ok || id != release.ID || id != hex.EncodeToString(digest[:]) {
		return errUnverified
	}
	var manifest struct {
		Kind           string `json:"kind"`
		ArtifactSHA256 string `json:"artifact_sha256"`
	}
	if err := json.Unmarshal(release.Manifest, &manifest); err != nil {
		return errUnverified
	}
	switch manifest.Kind {
	case "source-experiment":
		if manifest.ArtifactSHA256 != origin.artifact {
			return errUnverified
		}
	case "bounded-retry":
		if id != origin.artifact {
			return errUnverified
		}
	default:
		return errUnverified
	}
	return nil
}

func (t *Traffic) probe(ctx context.Context, id string) (time.Duration, error) {
	origin, exists := t.origins[id]
	if !exists {
		return 0, errors.New("release origin is not configured")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.probe.String(), nil)
	if err != nil {
		return 0, err
	}
	if t.probeToken != "" {
		req.Header.Set("Authorization", "Bearer "+t.probeToken)
	}
	started := time.Now()
	res, err := t.probeClient.Do(req)
	if err != nil {
		return time.Since(started), errors.New("origin probe unavailable")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1025))
	elapsed := time.Since(started)
	var proof struct {
		Artifact   string            `json:"artifact_sha256"`
		Executable string            `json:"executable_sha256"`
		Build      *BuildAttestation `json:"build_attestation"`
	}
	if err != nil || len(raw) > 1024 || res.StatusCode != http.StatusOK ||
		json.Unmarshal(raw, &proof) != nil || proof.Artifact != origin.artifact {
		return elapsed, errors.New("origin probe failed or digest differs")
	}
	// Capability releases use their manifest ID as the configured artifact digest.
	if len(t.buildKey) != 0 && id != origin.artifact &&
		(proof.Build == nil || proof.Build.Verify(t.buildKey, id, origin.artifact, proof.Executable) != nil) {
		return elapsed, errors.New("source origin lacks a valid runtime build attestation")
	}
	return elapsed, nil
}

func (t *Traffic) stickyMAC(seed []byte) []byte {
	mac := hmac.New(sha256.New, t.sticky)
	mac.Write(seed)
	return mac.Sum(nil)
}

func (t *Traffic) selectCanary(w http.ResponseWriter, r *http.Request) (bool, error) {
	if cookie, err := r.Cookie(stickyCookie); err == nil {
		decoded, err := hex.DecodeString(cookie.Value)
		if err == nil && len(decoded) == 32 {
			sum := t.stickyMAC(decoded[:16])
			if hmac.Equal(decoded[16:], sum[:16]) {
				return bucket(sum) < 500, nil
			}
		}
	}
	seed := make([]byte, 16, 32)
	if _, err := rand.Read(seed); err != nil {
		return false, err
	}
	sum := t.stickyMAC(seed)
	value := append(seed, sum[:16]...)
	http.SetCookie(w, &http.Cookie{
		Name: stickyCookie, Value: hex.EncodeToString(value), Path: "/", HttpOnly: true,
		Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode, MaxAge: 86400,
	})
	return bucket(sum) < 500, nil
}

func bucket(sum []byte) int {
	value := uint32(sum[0])<<24 | uint32(sum[1])<<16 | uint32(sum[2])<<8 | uint32(sum[3])
	return int((uint64(value) * 10000) >> 32)
}
