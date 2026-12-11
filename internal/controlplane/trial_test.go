package controlplane

import (
	"archive/tar"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

func TestTrustKernelSourcePathsAfterMove(t *testing.T) {
	for _, source := range []string{
		"main.go", "engine.go", "approval.go", "sandbox/src/main.rs", "deployment/traffic.go",
		"internal/controlplane/server.go", "internal/controlplane/schema.go", "internal/controlplane/schema/core.sql",
		"internal/controlplane/engine.go", "internal/controlplane/approval.go", "INTERNAL/CONTROLPLANE/release.go",
		"internal/workflow/workflow.go",
	} {
		if !isTrustPath(source) {
			t.Errorf("trust-kernel path became editable: %s", source)
		}
	}
	for _, source := range []string{"server.go", "schema.go", "internal/controlplane/engine_test.go", "internal/application/workflow.go"} {
		if isTrustPath(source) {
			t.Errorf("unrelated source became protected: %s", source)
		}
	}
}

func TestReviewedPlanProducesOnlyPinnedEdits(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	ctx := context.Background()
	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "core.autocrlf=false", "-c", "user.name=Evolver Test", "-c", "user.email=evolver@example.invalid"}, args...)...)
		cmd.Env = restrictedEnvironment()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	const current = "int example(void) { return 0; }\n"
	const improved = "int example(void) { return 1; }\n"
	const filename = "example.c"
	if err := os.WriteFile(filepath.Join(repo, filename), []byte(current), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", filename)
	git("commit", "--quiet", "-m", "Baseline")
	revision := git("rev-parse", "HEAD")
	prior := researchFinding{EvaluationSHA256: strings.Repeat("a", 64), SuiteSHA256: strings.Repeat("b", 64), MeasuredCandidates: 1}
	var forgePrior atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input researchRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid input", 400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer research-token" || input.Commit != revision ||
			len(input.EditableFiles) != 1 || input.EditableFiles[0].SHA256 != sourceDigest([]byte(current)) ||
			len(input.PriorFindings) != 1 || input.PriorFindings[0].EvaluationSHA256 != prior.EvaluationSHA256 {
			http.Error(w, "missing pinned context", 400)
			return
		}
		output := researchPlan{
			Schema: 1, Commit: revision, Objective: input.Objective, References: input.ReferencePins,
			Alternatives: []sourceProposal{
				{"example", "Return one per the fixture requirement.", []sourceEdit{{filename, input.EditableFiles[0].SHA256, improved}}},
			},
		}
		if forgePrior.Load() {
			output.PriorFindings = []researchFinding{prior}
		}
		_ = json.NewEncoder(w).Encode(output)
	}))
	defer server.Close()
	config := trialConfig{GitRepository: repo, EditablePaths: []string{filename}}
	planner := researchConfig{Endpoint: server.URL, Model: "fixture", priorFindings: []researchFinding{prior}}
	plan, err := planner.plan(ctx, config, "Update the example return value", "research-token")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.PriorFindings) != 1 || plan.PriorFindings[0].EvaluationSHA256 != prior.EvaluationSHA256 {
		t.Fatal("checked research context was not pinned in the plan")
	}
	forgePrior.Store(true)
	if _, err := planner.plan(ctx, config, "Update the example return value", "research-token"); err == nil ||
		!strings.Contains(err.Error(), "attempted to attach prior findings") {
		t.Fatalf("provider-owned research memory was accepted: %v", err)
	}
	work := t.TempDir()
	workspace, err := config.startWorkspace(work)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := workspace.proposal(ctx, revision, plan.Alternatives[0].Edits)
	if err != nil || !strings.Contains(patch, "+int example(void) { return 1; }") {
		t.Fatalf("patch: %v %s", err, patch)
	}
	if status := git("status", "--porcelain"); status != "" {
		t.Fatalf("primary checkout changed: %s", status)
	}
	if list := git("worktree", "list", "--porcelain"); strings.Count(list, "worktree ") != 1 {
		t.Fatalf("worktree leaked: %s", list)
	}
	base := filepath.Join(work, "base.tar")
	if err := writeSourceArchive(ctx, workspace, revision, []string{filename}, base); err != nil {
		t.Fatal(err)
	}
	artifact := filepath.Join(work, "candidate.tar")
	hash, err := rewriteArchive(base, artifact, plan.Alternatives[0].Edits)
	if err != nil || !sha256ID.MatchString(hash) {
		t.Fatalf("archive: %s %v", hash, err)
	}
	f, err := os.Open(artifact)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	h, err := tr.Next()
	if err != nil || h.Name != filename {
		t.Fatalf("unexpected archive entry: %+v %v", h, err)
	}
	data, err := io.ReadAll(tr)
	if err != nil || string(data) != improved {
		t.Fatalf("unexpected artifact content: %s %v", data, err)
	}
	t.Run("sandbox protocol and independent publication", func(t *testing.T) {
		testTrialPipeline(t, ctx, config, plan)
	})
	plan.Alternatives[0].Edits[0].BaseSHA256 = strings.Repeat("0", 64)
	if err := validatePlan(ctx, config, workspace, plan); err == nil {
		t.Fatal("stale patch accepted")
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) == 6 && os.Args[1] == "run" && os.Args[2] == "--config" &&
		filepath.Base(os.Args[3]) == "evolver-test-fixture.json" && os.Args[4] == "--input" {
		counter, err := os.OpenFile(filepath.Join(filepath.Dir(os.Args[3]), "sandbox-invocations"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if _, err := counter.WriteString("1\n"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		_ = counter.Close()
		if err := fixtureMeasurements(os.Args[5], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fixtureMeasurements(archive string, output io.Writer) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	r := tar.NewReader(f)
	if _, err := r.Next(); err != nil {
		return err
	}
	source, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	improved := strings.Contains(string(source), "return 1")
	cases := []map[string]any{}
	for i, id := range []string{"existing", "fix", "novel"} {
		cases = append(cases, map[string]any{
			"id": id, "evidence_id": fmt.Sprintf("case-%t-%d", improved, i),
			"success": i != 1 || improved, "latency_ms": 10, "tokens": 4, "cpu_ms": 1,
			"peak_memory_bytes": 40, "tool_calls": 1, "tool_errors": 0, "safety_violations": 0,
		})
	}
	gates := map[string]map[string]any{}
	for _, gate := range []string{"build", "code_quality", "functional", "behavior", "performance", "security", "permissions"} {
		gates[gate] = map[string]any{"passed": true, "evidence_id": gate + "-fixture"}
	}
	observations, err := json.Marshal(map[string]any{"cases": cases, "gates": gates})
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(map[string]any{
		"status": "passed", "exit_code": 0, "duration_ms": 15, "output": string(observations), "output_truncated": false,
	})
}

func testTrialPipeline(t *testing.T, ctx context.Context, config trialConfig, plan researchPlan) {
	t.Setenv(githubReleaseRepositoryEnv, "")
	t.Setenv(githubReleaseTokenEnv, "")
	t.Helper()
	python, err := exec.LookPath("python")
	if err != nil {
		t.Skip("Python unavailable")
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	config.ArchivePaths = []string{"example.c"}
	config.SandboxBinary, config.SandboxConfig = binary, filepath.Join(dir, "evolver-test-fixture.json")
	if err := os.WriteFile(config.SandboxConfig, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.SandboxInputDir, config.PythonBinary = dir, python
	config.Evaluator, err = filepath.Abs("../../evaluation/evaluate.py")
	if err != nil {
		t.Fatal(err)
	}
	config.Suite = filepath.Join(dir, "suite.json")
	suite := `{"schema":1,"cases":[{"id":"existing","group":"historical_success","critical":true},
	    {"id":"fix","group":"historical_failure","critical":false},{"id":"novel","group":"novel","critical":true}],
		"policy":{"max_regression_bps":0,"max_p95_latency_increase_bps":0,"max_mean_tokens_increase_bps":0}}`
	if err := os.WriteFile(config.Suite, []byte(suite), 0600); err != nil {
		t.Fatal(err)
	}
	experiment := filepath.Join(dir, "experiment")
	report, err := config.runExperiment(ctx, plan, experiment)
	if err != nil || report.Selected == nil || *report.Selected != "example" {
		t.Fatalf("experiment: %+v %v", report, err)
	}
	if report.measuredFinding == nil || report.measuredFinding.Selected == nil || report.measuredFinding.Selected.HistoricalRecoveryBPS != 10000 {
		t.Fatalf("completed paired evaluation did not produce a checked research finding: %+v", report.measuredFinding)
	}
	measurement := filepath.Join(experiment, "candidate-01", "sandbox.json")
	if err := os.Remove(measurement); err != nil {
		t.Fatal(err)
	}
	resumed, err := config.runCheckpointedExperiment(ctx, plan, experiment, true)
	if err != nil || resumed.Selected == nil || *resumed.Selected != *report.Selected {
		t.Fatalf("resume did not restore the original comparison: %+v %v", resumed, err)
	}
	if resumed.measuredFinding == nil || resumed.measuredFinding.EvaluationSHA256 != report.measuredFinding.EvaluationSHA256 {
		t.Fatalf("checkpointed experiment changed its checked finding: %+v", resumed.measuredFinding)
	}
	if _, err := os.Stat(measurement); err != nil {
		t.Fatalf("committed measurement was not restored: %v", err)
	}
	invocations, err := os.ReadFile(filepath.Join(dir, "sandbox-invocations"))
	if err != nil || string(invocations) != "1\n1\n" {
		t.Fatalf("verified baseline/candidate were rerun: %q %v", invocations, err)
	}
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	public, evaluator, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVOLVER_RELEASE_SEED", base64.StdEncoding.EncodeToString(key.Seed()))
	t.Setenv("EVOLVER_EVALUATION_PUBLIC_KEY", base64.StdEncoding.EncodeToString(public))
	t.Setenv("EVOLVER_CODE_RELEASE_DIR", t.TempDir())
	approval, err := os.ReadFile(filepath.Join(experiment, "approval.json"))
	if err != nil {
		t.Fatal(err)
	}
	signature := filepath.Join(dir, "approval.signature")
	configFile := filepath.Join(dir, "config.json")
	if err := saveJSON(configFile, config); err != nil {
		t.Fatal(err)
	}
	args := []string{"-config", configFile, "-out", experiment, "-signature", signature}
	if err := os.WriteFile(signature, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, approval))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := runPublishCommand(ctx, args, io.Discard); err == nil {
		t.Fatal("release signer impersonated evaluator")
	}
	if err := os.WriteFile(signature, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(evaluator, approval))), 0600); err != nil {
		t.Fatal(err)
	}
	var result strings.Builder
	if err := runPublishCommand(ctx, args, &result); err != nil || !strings.Contains(result.String(), "candidate_release") {
		t.Fatalf("publish: %s %v", result.String(), err)
	}
	t.Run("scheduled source approval", func(t *testing.T) {
		verifyAutomaticSourcePublication(t, config, experiment, key, evaluator, approval)
	})
	if err := os.WriteFile(filepath.Join(experiment, "baseline.tar"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.runCheckpointedExperiment(ctx, plan, experiment, true); err == nil {
		t.Fatal("resumed with an altered baseline artifact")
	}
}

func TestSourceRegistryRejectsArtifactTampering(t *testing.T) {
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := sourceRegistry{t.TempDir(), key}
	file := filepath.Join(t.TempDir(), "source.tar")
	contents := []byte("test artifact")
	if err := os.WriteFile(file, contents, 0600); err != nil {
		t.Fatal(err)
	}
	manifest := sourceManifest{
		Schema: 1, Kind: "source-experiment", Role: "candidate", BaseCommit: strings.Repeat("a", 40),
		ArtifactSHA256: sourceDigest(contents), BaselineSHA256: strings.Repeat("d", 64), SuiteSHA256: strings.Repeat("b", 64), EvaluationSHA256: strings.Repeat("c", 64), CandidateID: "fixture",
	}
	id, err := registry.publish(file, manifest)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := registry.publish(file, manifest)
	if err != nil || retry != id {
		t.Fatalf("publication not idempotent: %s %v", retry, err)
	}
	if err := registry.verify(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registry.dir, id, "artifact.tar"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := registry.verify(context.Background(), id); err == nil {
		t.Fatal("tampered source release verified")
	}
}
