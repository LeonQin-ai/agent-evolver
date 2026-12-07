package deployment

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"regexp"
)

const buildStatementDomain = "agent-evolver:staged-runtime:v1\x00"

var buildTarget = regexp.MustCompile(`^[a-z0-9]{2,16}/[a-z0-9]{2,16}$`)

// BuildManifest binds one executable to the signed source release and build target.
type BuildManifest struct {
	Schema               int    `json:"schema"`
	ReleaseID            string `json:"release_id"`
	SourceArtifactSHA256 string `json:"source_artifact_sha256"`
	ExecutableSHA256     string `json:"executable_sha256"`
	Target               string `json:"target"`
}

// BuildAttestation is signed by the builder, separately from the source release.
type BuildAttestation struct {
	Manifest  BuildManifest `json:"manifest"`
	Signature []byte        `json:"signature"`
}

func (m BuildManifest) statement() ([]byte, error) {
	if m.Schema != 1 || !releaseID.MatchString(m.ReleaseID) || !releaseID.MatchString(m.SourceArtifactSHA256) ||
		!releaseID.MatchString(m.ExecutableSHA256) || !buildTarget.MatchString(m.Target) {
		return nil, errors.New("invalid runtime build manifest")
	}
	data, err := json.Marshal(m)
	return append([]byte(buildStatementDomain), data...), err
}

// SignBuildAttestation signs the builder's declaration after source and executable verification.
func SignBuildAttestation(manifest BuildManifest, key ed25519.PrivateKey) (BuildAttestation, error) {
	if len(key) != ed25519.PrivateKeySize {
		return BuildAttestation{}, errors.New("runtime attestation requires an Ed25519 private key")
	}
	statement, err := manifest.statement()
	if err != nil {
		return BuildAttestation{}, err
	}
	return BuildAttestation{Manifest: manifest, Signature: ed25519.Sign(key, statement)}, nil
}

// Verify checks the independently pinned builder signature and expected digests.
func (a BuildAttestation) Verify(key ed25519.PublicKey, release, source, executable string) error {
	m := a.Manifest
	if len(key) != ed25519.PublicKeySize || m.ReleaseID != release || m.SourceArtifactSHA256 != source || m.ExecutableSHA256 != executable {
		return errors.New("runtime attestation does not match the release and executable")
	}
	statement, err := m.statement()
	if err != nil || !ed25519.Verify(key, statement, a.Signature) {
		return errors.New("runtime attestation signature is invalid")
	}
	return nil
}
