package controlplane

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const evolvedVersionPrefix = "0.1.0-evolved.r"

type githubReleaseCandidate struct {
	SourceID       string `json:"source_id"`
	BaseCommit     string `json:"base_commit"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	AppVersion     string `json:"app_version"`
	Tag            string `json:"tag"`
}

// RunGitHubRelease prepares or applies an independently approved source bundle.
// The runner performs the platform tests and uses separate credentials to publish.
func RunGitHubRelease(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "fetch" && args[0] != "apply") {
		return errors.New("usage: evolver-github-release fetch|apply -public-key KEY -source-id ID")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	source := flags.String("source-id", "", "signed candidate release ID")
	publicKey := flags.String("public-key", "", "pinned base64 Ed25519 release public key")
	var registry, bundle, checkout string
	if args[0] == "fetch" {
		flags.StringVar(&registry, "registry", "", "HTTPS source registry base URL")
		flags.StringVar(&bundle, "out", "", "new output directory")
	} else {
		flags.StringVar(&bundle, "bundle", "", "downloaded signed source bundle")
		flags.StringVar(&checkout, "checkout", "", "clean Light Agent checkout")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	key, err := base64.StdEncoding.DecodeString(*publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize || !sha256ID.MatchString(*source) || bundle == "" || flags.NArg() != 0 {
		return errors.New("expected a pinned release public key, candidate ID, and bundle directory")
	}
	var candidate githubReleaseCandidate
	if args[0] == "fetch" {
		candidate, err = fetchGitHubCandidate(ctx, registry, os.Getenv("EVOLVER_SOURCE_REGISTRY_TOKEN"), *source, key, bundle)
	} else {
		candidate, err = applyGitHubCandidate(ctx, bundle, checkout, *source, key)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(candidate)
}

func githubCandidate(raw []byte, id string, key ed25519.PublicKey) (githubReleaseCandidate, error) {
	var candidate githubReleaseCandidate
	var envelope signedRelease
	if err := strictJSON(raw, &envelope); err != nil {
		return candidate, err
	}
	manifest, err := verifySourceEnvelope(id, envelope, key)
	if err != nil {
		return candidate, err
	}
	if manifest.Role != "candidate" || len(manifest.BaseCommit) != 40 {
		return candidate, errors.New("GitHub packaging requires a signed candidate and a GitHub commit SHA")
	}
	return githubReleaseCandidate{
		SourceID: id, BaseCommit: manifest.BaseCommit, ArtifactSHA256: manifest.ArtifactSHA256,
		AppVersion: evolvedVersionPrefix + id[:16], Tag: "v" + evolvedVersionPrefix + id,
	}, nil
}

func fetchGitHubCandidate(ctx context.Context, registry, token, id string, key ed25519.PublicKey, destination string) (githubReleaseCandidate, error) {
	var candidate githubReleaseCandidate
	base, err := approvedURL(registry, false)
	if err != nil || base.RawQuery != "" || base.ForceQuery || strings.TrimSpace(token) == "" {
		return candidate, errors.New("source registry requires an HTTPS base URL and registry credential")
	}
	client := &http.Client{Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	endpoint := base.JoinPath("v1", "code-releases", id)
	read := func(resource string, limit int64) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := client.Do(req)
		if err != nil {
			return nil, errors.New("source registry request failed")
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("source registry returned HTTP %d", res.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err != nil || int64(len(data)) > limit {
			return nil, errors.New("source registry download failed or exceeded its byte limit")
		}
		return data, nil
	}
	raw, err := read(endpoint.String(), 64<<10)
	if err != nil {
		return candidate, err
	}
	candidate, err = githubCandidate(raw, id, key)
	if err != nil {
		return candidate, err
	}
	archive, err := read(endpoint.JoinPath("artifact").String(), maxArchiveBytes)
	if err != nil {
		return candidate, err
	}
	if sourceDigest(archive) != candidate.ArtifactSHA256 {
		return candidate, errors.New("downloaded source archive failed SHA-256 verification")
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return candidate, err
	}
	if err := os.WriteFile(filepath.Join(destination, "release.json"), raw, 0600); err != nil {
		return candidate, err
	}
	return candidate, os.WriteFile(filepath.Join(destination, "artifact.tar"), archive, 0600)
}

func applyGitHubCandidate(ctx context.Context, bundle, checkout, id string, key ed25519.PublicKey) (githubReleaseCandidate, error) {
	var candidate githubReleaseCandidate
	if checkout == "" {
		return candidate, errors.New("apply requires a clean checkout directory")
	}
	raw, err := readLimited(filepath.Join(bundle, "release.json"), 64<<10)
	if err != nil {
		return candidate, err
	}
	candidate, err = githubCandidate(raw, id, key)
	if err != nil {
		return candidate, err
	}
	archive, err := readLimited(filepath.Join(bundle, "artifact.tar"), maxArchiveBytes)
	if err != nil {
		return candidate, err
	}
	if sourceDigest(archive) != candidate.ArtifactSHA256 {
		return candidate, errors.New("source archive failed SHA-256 verification")
	}
	checkout, err = filepath.Abs(checkout)
	if err != nil {
		return candidate, err
	}
	scratch, err := os.MkdirTemp("", "evolver-github-hooks-")
	if err != nil {
		return candidate, err
	}
	defer os.Remove(scratch)
	w := workspace{hooks: scratch}
	head, err := gitResult(w.git(ctx, checkout, "rev-parse", "--verify", "HEAD^{commit}"))
	if err != nil || strings.TrimSpace(string(head)) != candidate.BaseCommit {
		return candidate, errors.New("checkout HEAD differs from the signed candidate baseline")
	}
	status, err := gitResult(w.git(ctx, checkout, "status", "--porcelain", "--untracked-files=all"))
	if err != nil {
		return candidate, fmt.Errorf("check the candidate checkout: %w", err)
	}
	if len(status) != 0 {
		return candidate, errors.New("candidate requires a fresh checkout")
	}
	tree, err := gitResult(w.git(ctx, checkout, "ls-tree", "-r", "-z", "HEAD"))
	if err != nil {
		return candidate, err
	}
	edits, err := candidateOverlay(archive, tree)
	if err != nil {
		return candidate, err
	}
	root, err := os.OpenRoot(checkout)
	if err != nil {
		return candidate, err
	}
	defer root.Close()
	for _, edit := range edits {
		name, err := filepath.Localize(edit.Path)
		if err != nil {
			return candidate, err
		}
		stat, err := root.Lstat(name)
		if err != nil || !stat.Mode().IsRegular() {
			return candidate, errors.New("signed source edit does not refer to a regular checkout file")
		}
		if err := root.WriteFile(name, []byte(edit.Content), stat.Mode().Perm()); err != nil {
			return candidate, err
		}
	}
	if _, err := gitResult(w.git(ctx, checkout, "diff", "--no-ext-diff", "--no-textconv", "--check", "HEAD", "--")); err != nil {
		return candidate, errors.New("source candidate failed Git diff validation")
	}
	return candidate, nil
}

func candidateOverlay(archive, tree []byte) ([]sourceEdit, error) {
	files := make(map[string]string)
	for _, entry := range strings.Split(string(tree), "\x00") {
		info, name, ok := strings.Cut(entry, "\t")
		if ok {
			files[name] = info
		}
	}
	seen := make(map[string]bool)
	reader := tar.NewReader(bytes.NewReader(archive))
	var edits []sourceEdit
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimSuffix(header.Name, "/")
		folded := strings.ToLower(name)
		if !cleanRepoPath(name) || seen[folded] {
			return nil, errors.New("invalid or duplicate source archive member")
		}
		seen[folded] = true
		if header.Typeflag == tar.TypeDir && header.Size == 0 {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return nil, errors.New("source archive contains a non-regular member")
		}
		mode := "100644"
		if header.Mode&0111 != 0 {
			mode = "100755"
		}
		object, ok := strings.CutPrefix(files[name], mode+" blob ")
		if !ok {
			return nil, errors.New("source archive adds a file or changes its mode")
		}
		payload, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		// GitHub's SHA-1 object format is used only to compare with the checked-out tree.
		// The downloaded archive and manifest use the signed SHA-256 digests above.
		hash := sha1.New()
		fmt.Fprintf(hash, "blob %d\x00", len(payload))
		hash.Write(payload)
		if hex.EncodeToString(hash.Sum(nil)) == object {
			continue
		}
		if !githubEditable(name) || len(edits) == 4 || len(payload) == 0 || len(payload) > 1<<20 ||
			!utf8.Valid(payload) || bytes.IndexByte(payload, 0) != -1 {
			return nil, errors.New("source candidate changes a protected path or exceeds the edit limits")
		}
		edits = append(edits, sourceEdit{Path: name, Content: string(payload)})
	}
	if len(edits) == 0 {
		return nil, errors.New("source archive contains no changes from its baseline")
	}
	return edits, nil
}

func githubEditable(name string) bool {
	if isTrustPath(name) || strings.HasPrefix(name, "backend/include/api/") ||
		name == "backend/include/action/credential_adapter.h" {
		return false
	}
	return strings.HasPrefix(name, "backend/src/") && strings.HasSuffix(name, ".c") ||
		strings.HasPrefix(name, "backend/include/") && strings.HasSuffix(name, ".h")
}
