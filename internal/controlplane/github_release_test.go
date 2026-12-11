package controlplane

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitHubReleaseAppliesOnlySignedCandidate(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo, "-c", "user.email=test@example.invalid", "-c", "user.name=Test"}, args...)...)
		data, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, data)
		}
		return strings.TrimSpace(string(data))
	}
	const source = "backend/src/infra/sample.c"
	const protected = "backend/build.ps1"
	const original = "int count(void) { return 1; }\n"
	const revised = "int count(void) { return 2; }\n"
	for name, data := range map[string]string{source: original, protected: "exit 0\n"} {
		file := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "--quiet")
	git("add", ".")
	git("commit", "--quiet", "-m", "fixture")
	head := git("rev-parse", "HEAD")
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	bundle := t.TempDir()
	makeBundle := func(role, commit string, files map[string]string) string {
		t.Helper()
		var archive bytes.Buffer
		writer := tar.NewWriter(&archive)
		for name, body := range files {
			if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		manifest := sourceManifest{Schema: 1, Kind: "source-experiment", Role: role, BaseCommit: commit,
			ArtifactSHA256: sourceDigest(archive.Bytes()), SuiteSHA256: sourceDigest([]byte("suite")), EvaluationSHA256: sourceDigest([]byte("evaluation"))}
		if role == "candidate" {
			manifest.CandidateID = "tested"
			manifest.BaselineSHA256 = sourceDigest([]byte("prior"))
		}
		statement, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		id := releaseHash(statement)
		envelope, err := json.Marshal(signedRelease{id, statement, ed25519.Sign(key, statement), pub})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundle, "release.json"), envelope, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundle, "artifact.tar"), archive.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, tc := range []struct {
		name, role, commit string
		files              map[string]string
	}{
		{"protected", "candidate", head, map[string]string{source: revised, protected: "exit 2\n"}},
		{"traversal", "candidate", head, map[string]string{"../sample.c": revised}},
		{"stale", "candidate", strings.Repeat("a", 40), map[string]string{source: revised}},
		{"baseline", "baseline", head, map[string]string{source: original}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := makeBundle(tc.role, tc.commit, tc.files)
			if _, err := applyGitHubCandidate(ctx, bundle, repo, id, pub); err == nil {
				t.Fatal("unreleasable source bundle was accepted")
			}
			if git("status", "--porcelain") != "" {
				t.Fatal("a rejected bundle changed the checkout")
			}
		})
	}
	id := makeBundle("candidate", head, map[string]string{source: revised, protected: "exit 0\n"})
	if _, err := applyGitHubCandidate(ctx, bundle, repo, id, make(ed25519.PublicKey, ed25519.PublicKeySize)); err == nil {
		t.Fatal("unexpected trust key was accepted")
	}
	if err := os.WriteFile(filepath.Join(bundle, "artifact.tar"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := applyGitHubCandidate(ctx, bundle, repo, id, pub); err == nil {
		t.Fatal("tampered archive was accepted")
	}
	id = makeBundle("candidate", head, map[string]string{source: revised, protected: "exit 0\n"})
	candidate, err := applyGitHubCandidate(ctx, bundle, repo, id, pub)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Tag != "v"+evolvedVersionPrefix+id || candidate.AppVersion != evolvedVersionPrefix+id[:16] || candidate.BaseCommit != head {
		t.Fatalf("unexpected release metadata: %+v", candidate)
	}
	data, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(source)))
	if err != nil || string(data) != revised || git("diff", "--name-only") != source {
		t.Fatalf("wrong resulting overlay: %q %v", data, err)
	}
}
