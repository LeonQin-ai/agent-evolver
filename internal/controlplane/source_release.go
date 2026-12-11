package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

type sourceManifest struct {
	Schema           int    `json:"schema"`
	Kind             string `json:"kind"`
	Role             string `json:"role"`
	BaseCommit       string `json:"base_commit"`
	ArtifactSHA256   string `json:"artifact_sha256"`
	BaselineSHA256   string `json:"baseline_sha256,omitempty"`
	SuiteSHA256      string `json:"suite_sha256"`
	EvaluationSHA256 string `json:"evaluation_sha256"`
	CandidateID      string `json:"candidate_id,omitempty"`
}

type sourceRegistry struct {
	dir string
	key ed25519.PrivateKey
}

func newSourceRegistry(required bool) (*sourceRegistry, error) {
	dir := os.Getenv("EVOLVER_CODE_RELEASE_DIR")
	if dir == "" && !required {
		return nil, nil
	}
	if !filepath.IsAbs(dir) {
		return nil, errors.New("EVOLVER_CODE_RELEASE_DIR must be an absolute trusted directory")
	}
	key, err := releaseKey(os.Getenv("EVOLVER_RELEASE_SEED"))
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, errors.New("source artifact publication requires a release signing key")
	}
	stat, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !stat.IsDir() {
		return nil, errors.New("source registry must be an existing directory")
	}
	return &sourceRegistry{dir, key}, nil
}

func archiveHash(archive *os.File) (string, error) {
	stat, err := archive.Stat()
	if err != nil {
		return "", err
	}
	if !stat.Mode().IsRegular() || stat.Size() > maxArchiveBytes {
		return "", errors.New("invalid release archive size/type")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(archive, maxArchiveBytes+1)); err != nil {
		return "", err
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (r sourceRegistry) publish(archive string, manifest sourceManifest) (string, error) {
	data, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	id := releaseHash(data)
	tmp, err := os.MkdirTemp(r.dir, ".publishing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	src, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer src.Close()
	if digest, err := archiveHash(src); err != nil || digest != manifest.ArtifactSHA256 {
		return "", errors.New("release archive differs from evaluated artifact")
	}
	dst, err := os.OpenFile(filepath.Join(tmp, "artifact.tar"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(&limitedWriter{io.MultiWriter(dst, hash), maxArchiveBytes}, src)
	if err = errors.Join(err, dst.Close()); err != nil {
		return "", err
	}
	if hex.EncodeToString(hash.Sum(nil)) != manifest.ArtifactSHA256 {
		return "", errors.New("archive changed during publication")
	}
	envelope := signedRelease{id, data, ed25519.Sign(r.key, data), r.key.Public().(ed25519.PublicKey)}
	// Keep the signed embedded manifest compact and byte-identical.
	raw, err := json.Marshal(envelope)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, "release.json"), raw, 0600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, filepath.Join(r.dir, id)); err != nil {
		_, artifact, loadErr := r.open(id)
		if loadErr != nil {
			return "", errors.Join(err, loadErr)
		}
		artifact.Close()
	}
	return id, nil
}

func (r sourceRegistry) open(id string) (signedRelease, *os.File, error) {
	var envelope signedRelease
	if !sha256ID.MatchString(id) {
		return envelope, nil, os.ErrNotExist
	}
	dir := filepath.Join(r.dir, id)
	if err := readJSONFile(filepath.Join(dir, "release.json"), 64<<10, &envelope); err != nil {
		return envelope, nil, err
	}
	manifest, err := verifySourceEnvelope(id, envelope, r.key.Public().(ed25519.PublicKey))
	if err != nil {
		return envelope, nil, err
	}
	archive, err := os.Open(filepath.Join(dir, "artifact.tar"))
	if err != nil {
		return envelope, nil, err
	}
	if hash, err := archiveHash(archive); err != nil || hash != manifest.ArtifactSHA256 {
		archive.Close()
		return envelope, nil, errors.New("source release archive digest invalid")
	}
	return envelope, archive, nil
}

func verifySourceEnvelope(id string, envelope signedRelease, public ed25519.PublicKey) (sourceManifest, error) {
	var manifest sourceManifest
	if len(public) != ed25519.PublicKeySize || envelope.ID != id || releaseHash(envelope.Manifest) != id ||
		!public.Equal(ed25519.PublicKey(envelope.PublicKey)) || !ed25519.Verify(public, envelope.Manifest, envelope.Signature) {
		return manifest, errors.New("source release hash or signature invalid")
	}
	if err := strictJSON(envelope.Manifest, &manifest); err != nil {
		return manifest, err
	}
	if manifest.Schema != 1 || manifest.Kind != "source-experiment" ||
		(manifest.Role != "baseline" && manifest.Role != "candidate") || !commitID.MatchString(manifest.BaseCommit) ||
		!sha256ID.MatchString(manifest.ArtifactSHA256) || !sha256ID.MatchString(manifest.SuiteSHA256) ||
		!sha256ID.MatchString(manifest.EvaluationSHA256) ||
		(manifest.Role == "candidate" && (!identifier.MatchString(manifest.CandidateID) ||
			!sha256ID.MatchString(manifest.BaselineSHA256) || manifest.BaselineSHA256 == manifest.ArtifactSHA256)) ||
		(manifest.Role == "baseline" && (manifest.CandidateID != "" || manifest.BaselineSHA256 != "")) {
		return manifest, errors.New("source release content invalid")
	}
	return manifest, nil
}

func (r sourceRegistry) verify(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, archive, err := r.open(id)
	if err == nil {
		err = archive.Close()
	}
	return err
}

func (r sourceRegistry) register(mux *http.ServeMux, token string, readTokens ...string) {
	endpoint := func(artifact bool) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			id := req.PathValue("id")
			envelope, file, err := r.open(id)
			if errors.Is(err, os.ErrNotExist) {
				http.NotFound(w, req)
				return
			}
			if err != nil {
				dbError(w, err)
				return
			}
			defer file.Close()
			if !artifact {
				writeJSON(w, http.StatusOK, envelope)
				return
			}
			info, err := file.Stat()
			if err != nil {
				dbError(w, err)
				return
			}
			w.Header().Set("Content-Type", "application/x-tar")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id+".tar"))
			http.ServeContent(w, req, id+".tar", info.ModTime(), file)
		}
	}
	mux.HandleFunc("GET /v1/code-releases/{id}", authorizedOperator(token, endpoint(false), readTokens...))
	mux.HandleFunc("GET /v1/code-releases/{id}/artifact", authorizedOperator(token, endpoint(true), readTokens...))
}
