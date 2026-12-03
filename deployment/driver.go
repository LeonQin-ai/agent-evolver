package deployment

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
)

// VerifiedRelease is a release manifest accepted using a configured trust root.
type VerifiedRelease struct {
	ID        string          `json:"id"`
	Manifest  json.RawMessage `json:"manifest"`
	Signature []byte          `json:"signature"`
}

// NewRegistryVerifier expects a collection URL ending in /v1/code-releases or
// /v1/releases. It uses the pinned key supplied by the provider operator.
func NewRegistryVerifier(collectionURL, token string, publicKey ed25519.PublicKey) (func(context.Context, string) (VerifiedRelease, error), error) {
	if len(publicKey) != ed25519.PublicKeySize {
		return nil, errors.New("registry verifier requires a pinned Ed25519 public key")
	}
	client, err := newAPIClient(collectionURL, token, false)
	if err != nil {
		return nil, err
	}
	pinned := bytes.Clone(publicKey)
	return func(ctx context.Context, id string) (VerifiedRelease, error) {
		var release VerifiedRelease
		if !releaseID.MatchString(id) {
			return release, errUnverified
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, client.url.JoinPath(id).String(), nil)
		if err != nil {
			return release, err
		}
		if err := client.do(req, &release); err != nil {
			return release, err
		}
		digest := tokenHash(string(release.Manifest))
		if release.ID != id || hex.EncodeToString(digest[:]) != id || !ed25519.Verify(pinned, release.Manifest, release.Signature) {
			return release, errUnverified
		}
		var manifest struct {
			Schema         int    `json:"schema"`
			Kind           string `json:"kind"`
			ArtifactSHA256 string `json:"artifact_sha256"`
		}
		if err := json.Unmarshal(release.Manifest, &manifest); err != nil || manifest.Schema != 1 {
			return release, errUnverified
		}
		switch manifest.Kind {
		case "bounded-retry":
		case "source-experiment":
			if !releaseID.MatchString(manifest.ArtifactSHA256) {
				return release, errUnverified
			}
		default:
			return release, errUnverified
		}
		return release, nil
	}, nil
}

// HTTPDriver delegates real traffic application and telemetry to an authenticated
// operator backend. It forwards only transitions and verified release data.
type HTTPDriver struct{ api platformClient }

func NewHTTPDriver(baseURL, token string) (*HTTPDriver, error) {
	api, err := newPlatform(baseURL, token)
	if err != nil {
		return nil, err
	}
	return &HTTPDriver{api}, nil
}

func (d *HTTPDriver) Apply(ctx context.Context, transition DriverTransition, candidate, baseline VerifiedRelease) error {
	type payload struct {
		Transition DriverTransition `json:"transition"`
		Candidate  *VerifiedRelease `json:"candidate,omitempty"`
		Baseline   VerifiedRelease  `json:"baseline"`
	}
	body := payload{Transition: transition, Baseline: baseline}
	if transition.TargetPhase != rolledBack {
		body.Candidate = &candidate
	}
	var ack struct {
		OperationID string `json:"operation_id"`
		Phase       phase  `json:"phase"`
	}
	if err := d.post(ctx, "traffic", transition.OperationID, body, &ack); err != nil {
		return err
	}
	if ack.OperationID != transition.OperationID || ack.Phase != transition.TargetPhase {
		return errors.New("traffic backend did not confirm requested operation")
	}
	return nil
}

func (d *HTTPDriver) Health(ctx context.Context, query HealthQuery) (DriverHealth, error) {
	var result DriverHealth
	err := d.post(ctx, "health", "", query, &result)
	return result, err
}

func (d *HTTPDriver) post(ctx context.Context, endpoint, key string, payload, response any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.api.url.JoinPath("v1", "evolver-driver", endpoint).String(), bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	return d.api.do(req, response)
}
