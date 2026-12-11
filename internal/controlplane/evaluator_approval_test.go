package controlplane

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIndependentEvaluatorApprovesAndReplaysSelectedCandidate(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	python, err := exec.LookPath("python")
	if err != nil {
		t.Skip("Python unavailable")
	}
	ctx := t.Context()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo, "-c", "core.autocrlf=false",
			"-c", "user.name=Evaluator Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
		cmd.Env = restrictedEnvironment()
		data, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git: %v: %s", err, data)
		}
		return strings.TrimSpace(string(data))
	}
	const path = "example.c"
	const initial = "int example(void) { return 0; }\n"
	if err := os.WriteFile(filepath.Join(repo, path), []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	git("init", "--quiet")
	git("add", path)
	git("commit", "--quiet", "-m", "evaluator fixture")
	plan := researchPlan{Schema: 1, Commit: git("rev-parse", "HEAD"), Objective: "Measure a bounded source change",
		Alternatives: []sourceProposal{
			{ID: "other", Edits: []sourceEdit{{Path: path, BaseSHA256: sourceDigest([]byte(initial)), Content: "int example(void) { return 2; }\n"}}},
			{ID: "selected", Edits: []sourceEdit{{Path: path, BaseSHA256: sourceDigest([]byte(initial)), Content: "int example(void) { return 1; }\n"}}},
		}}

	dir := t.TempDir()
	config := trialConfig{GitRepository: repo, EditablePaths: []string{path}, ArchivePaths: []string{path},
		SandboxConfig: filepath.Join(dir, "evolver-test-fixture.json"), SandboxInputDir: dir,
		PythonBinary: python, Suite: filepath.Join(dir, "suite.json")}
	config.SandboxBinary, err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config.Evaluator, err = filepath.Abs("../../evaluation/evaluate.py")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.SandboxConfig, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const suite = `{"schema":1,"cases":[{"id":"existing","group":"historical_success","critical":true},
		{"id":"fix","group":"historical_failure","critical":false},{"id":"novel","group":"novel","critical":true}],
		"policy":{"max_regression_bps":0,"max_p95_latency_increase_bps":0,"max_mean_tokens_increase_bps":0}}`
	if err := os.WriteFile(config.Suite, []byte(suite), 0600); err != nil {
		t.Fatal(err)
	}
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVOLVER_EVALUATOR_SIGNING_SEED", base64.StdEncoding.EncodeToString(key.Seed()))
	configFile := filepath.Join(dir, "evaluator.json")
	if err := saveJSON(configFile, config); err != nil {
		t.Fatal(err)
	}
	artifactRoot := t.TempDir()
	attempt := filepath.Join(artifactRoot, "run-7-attempt-1")
	if err := os.Mkdir(filepath.Join(artifactRoot, "run-8-attempt-1"), 0700); err != nil {
		t.Fatal(err)
	}
	report, err := config.runExperiment(ctx, plan, attempt)
	if err != nil || report.Selected == nil || *report.Selected != "selected" {
		t.Fatalf("original evaluation did not select the fixture candidate: %v (%v)", report.Selected, err)
	}
	inbox := t.TempDir()
	args := []string{"-config", configFile, "-watch-root", artifactRoot, "-inbox", inbox}
	var receipt bytes.Buffer
	if err := runEvaluatorApprovalCommand(ctx, args, &receipt); err != nil {
		t.Fatal(err)
	}
	var receipts []evaluatorReceipt
	if err := strictJSON(receipt.Bytes(), &receipts); err != nil || len(receipts) != 1 ||
		receipts[0].RunID != 7 || receipts[0].Candidate != "selected" ||
		receipts[0].PublicKey != base64.StdEncoding.EncodeToString(public) {
		t.Fatalf("unexpected approval receipt: %s (%v)", receipt.Bytes(), err)
	}
	approved, err := os.ReadFile(filepath.Join(attempt, "approval.json"))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile(filepath.Join(inbox, "run-7.sig"))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil || !ed25519.Verify(public, approved, signature) {
		t.Fatal("detached approval signature did not verify over original approval bytes")
	}
	if err := runEvaluatorApprovalCommand(ctx, args, io.Discard); err != nil {
		t.Fatalf("watch retry: %v", err)
	}
	invocations, err := os.ReadFile(filepath.Join(dir, "sandbox-invocations"))
	if err != nil || strings.Count(string(invocations), "1\n") != 5 {
		t.Fatalf("expected three initial and two fresh sandbox measurements, got %q (%v)", invocations, err)
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if err := fixtureMeasurements(filepath.Join(attempt, "baseline.tar"), w); err != nil {
			http.Error(w, "fixture measurement failed", http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	config.SandboxURL = server.URL
	config.SandboxBinary, config.SandboxConfig, config.SandboxInputDir = "", "", ""
	t.Setenv("EVOLVER_SANDBOX_TOKEN", strings.Repeat("a", 32))
	if err := saveJSON(configFile, config); err != nil {
		t.Fatal(err)
	}
	rejected := filepath.Join(inbox, "independent-rejected.sig")
	args = []string{"-config", configFile, "-out", attempt, "-signature", rejected}
	if err := runEvaluatorApprovalCommand(ctx, args, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "did not qualify in the independent sandbox replay") || calls.Load() != 2 {
		t.Fatalf("shared approval was not rejected after fresh measurements: %v (%d calls)", err, calls.Load())
	}
	if _, err := os.Stat(rejected); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed replay produced a signature: %v", err)
	}

	var approval experimentApproval
	if err := json.Unmarshal(approved, &approval); err != nil {
		t.Fatal(err)
	}
	approval.EvaluationSHA256 = strings.Repeat("0", 64)
	if err := saveJSON(filepath.Join(attempt, "approval.json"), approval); err != nil {
		t.Fatal(err)
	}
	if err := runEvaluatorApprovalCommand(ctx, args, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "reproduced original evaluation") || calls.Load() != 2 {
		t.Fatalf("altered original approval reached fresh replay: %v (%d calls)", err, calls.Load())
	}
}
