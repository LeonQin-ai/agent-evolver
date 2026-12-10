package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type sandboxResult struct {
	Status          string `json:"status"`
	ExitCode        *int   `json:"exit_code"`
	DurationMS      uint64 `json:"duration_ms"`
	Output          string `json:"output"`
	OutputTruncated bool   `json:"output_truncated"`
	Error           string `json:"error"`
}

type measuredArtifact struct {
	ArtifactSHA256 string          `json:"artifact_sha256"`
	Cases          json.RawMessage `json:"cases"`
}

type measuredCandidate struct {
	measuredArtifact
	ID    string          `json:"id"`
	Gates json.RawMessage `json:"gates"`
}

type trialSamples struct {
	Schema            int                 `json:"schema"`
	Suite             string              `json:"suite_sha256"`
	Baseline          measuredArtifact    `json:"baseline"`
	Candidates        []measuredCandidate `json:"candidates"`
	SandboxDurationMS uint64              `json:"sandbox_duration_ms"`
}

type trialReport struct {
	Schema          int               `json:"schema"`
	Commit          string            `json:"base_commit"`
	Selected        *string           `json:"selected"`
	Evaluation      json.RawMessage   `json:"evaluation"`
	Rejected        map[string]string `json:"rejected"`
	measuredFinding *researchFinding
}

const sandboxCallTimeout = 30 * time.Minute

func trustedCommand(ctx context.Context, limit int64, binary string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = restrictedEnvironment()
	var out, diagnostics bytes.Buffer
	cmd.Stdout = &limitedWriter{&out, limit}
	cmd.Stderr = &limitedWriter{&diagnostics, 16 << 10}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(binary), err, strings.TrimSpace(diagnostics.String()))
	}
	return out.Bytes(), nil
}

func (c trialConfig) measure(ctx context.Context, archive string) (sandboxResult, error) {
	release, err := sandboxBudget(ctx, archive)
	if err != nil {
		return sandboxResult{}, err
	}
	call, cancel := context.WithTimeout(ctx, sandboxCallTimeout)
	defer cancel()
	var output []byte
	if c.SandboxURL != "" {
		output, err = remoteSandbox(call, c.SandboxURL, os.Getenv("EVOLVER_SANDBOX_TOKEN"), archive)
	} else {
		output, err = c.localMeasurement(call, archive)
	}
	if err != nil {
		return sandboxResult{}, err
	}
	var vm sandboxResult
	if err := json.Unmarshal(output, &vm); err != nil {
		return vm, fmt.Errorf("invalid sandbox result: %w", err)
	}
	if err := validateSandboxMeasurement(vm); err != nil {
		return vm, err
	}
	return vm, release()
}

func validateSandboxMeasurement(vm sandboxResult) error {
	switch vm.Status {
	case "passed":
		if vm.OutputTruncated || vm.ExitCode == nil || *vm.ExitCode != 0 {
			return errors.New("incomplete sandbox measurements")
		}
	case "failed", "timeout":
	default:
		return fmt.Errorf("sandbox infrastructure reported %q", vm.Status)
	}
	return nil
}

func (c trialConfig) localMeasurement(ctx context.Context, archive string) ([]byte, error) {
	source, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	defer source.Close()
	spool, err := os.CreateTemp(c.SandboxInputDir, "candidate-*.tar")
	if err != nil {
		return nil, err
	}
	defer os.Remove(spool.Name())
	_, err = io.Copy(spool, source)
	if err = errors.Join(err, spool.Close()); err != nil {
		return nil, err
	}
	return trustedCommand(ctx, 512<<10, c.SandboxBinary, "run", "--config", c.SandboxConfig, "--input", spool.Name())
}

func guestMeasurements(output string) (measuredCandidate, error) {
	var measured measuredCandidate
	var data struct {
		Cases json.RawMessage `json:"cases"`
		Gates json.RawMessage `json:"gates"`
	}
	if err := strictJSON([]byte(output), &data); err != nil {
		return measured, err
	}
	if len(data.Cases) == 0 || data.Cases[0] != '[' {
		return measured, errors.New("trusted suite must emit cases array")
	}
	measured.Cases, measured.Gates = data.Cases, data.Gates
	return measured, nil
}

func runExperimentCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("experiment", flag.ContinueOnError)
	configPath := flags.String("config", "", "trusted experiment settings")
	planPath := flags.String("plan", "", "reviewed research plan")
	outputDir := flags.String("out", "", "artifact directory")
	resume := flags.Bool("resume", false, "reuse verified checkpoints in an existing experiment")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || *planPath == "" || *outputDir == "" || flags.NArg() != 0 {
		return errors.New("usage: agent-evolver experiment -config FILE -plan FILE -out DIRECTORY [-resume]")
	}
	var config trialConfig
	if err := readJSONFile(*configPath, 64<<10, &config); err != nil {
		return err
	}
	if err := config.validate(); err != nil {
		return err
	}
	var plan researchPlan
	if err := readJSONFile(*planPath, 16<<20, &plan); err != nil {
		return err
	}
	absolute, err := filepath.Abs(*outputDir)
	if err != nil {
		return err
	}
	report, err := config.runCheckpointedExperiment(ctx, plan, absolute, *resume)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

func (c trialConfig) runExperiment(ctx context.Context, plan researchPlan, out string) (trialReport, error) {
	return c.runCheckpointedExperiment(ctx, plan, out, false)
}

func (c trialConfig) runCheckpointedExperiment(ctx context.Context, plan researchPlan, out string, resume bool) (trialReport, error) {
	report := trialReport{Schema: 1, Commit: plan.Commit, Rejected: map[string]string{}}
	tmp, err := os.MkdirTemp("", "evolver-trial-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(tmp)
	w, err := c.startWorkspace(tmp)
	if err != nil {
		return report, err
	}
	if err := validatePlan(ctx, c, w, plan); err != nil {
		return report, err
	}
	suiteDigest, err := trustedCommand(ctx, 8<<10, c.PythonBinary, c.Evaluator, "--suite", c.Suite, "--digest")
	if err != nil {
		return report, err
	}
	pin := strings.TrimSpace(string(suiteDigest))
	if !sha256ID.MatchString(pin) {
		return report, errors.New("evaluator returned invalid suite digest")
	}
	journal, err := openExperimentJournal(out, resume)
	if err != nil {
		return report, err
	}
	if err := c.pinTrialInputs(journal, plan, pin); err != nil {
		return report, err
	}
	raw := filepath.Join(tmp, "raw.tar")
	if err := writeSourceArchive(ctx, w, plan.Commit, c.ArchivePaths, raw); err != nil {
		return report, err
	}
	baseDigest, err := checkpointedBaseline(journal, raw, filepath.Join(tmp, "baseline.tar"))
	if err != nil {
		return report, err
	}
	const baseArchive = "baseline.tar"
	baseline, err := c.checkpointedMeasurement(ctx, journal, "baseline", baseArchive, "baseline.vm.json", baseDigest)
	if err != nil {
		return report, err
	}
	if baseline.Status != "passed" {
		return report, fmt.Errorf("baseline guest suite %s", baseline.Status)
	}
	base, err := guestMeasurements(baseline.Output)
	if err != nil {
		return report, err
	}
	base.ArtifactSHA256 = baseDigest
	if baseline.DurationMS > 1<<53-1 {
		return report, errors.New("baseline measurement duration exceeds the evidence range")
	}
	samples := trialSamples{Schema: 1, Suite: pin, Baseline: base.measuredArtifact, SandboxDurationMS: baseline.DurationMS}
	for i, proposal := range plan.Alternatives {
		slot := fmt.Sprintf("candidate-%02d", i+1)
		artifact, skipped, err := checkpointedProposal(ctx, w, journal, plan.Commit, proposal, raw, tmp, slot)
		if err != nil {
			return report, err
		}
		if skipped {
			report.Rejected[proposal.ID] = "patch_preparation_failed"
			continue
		}
		vm, err := c.checkpointedMeasurement(ctx, journal, proposal.ID, slot+"/source.tar", slot+"/sandbox.json", artifact)
		if err != nil {
			return report, err
		}
		if vm.DurationMS > (1<<53-1)-samples.SandboxDurationMS {
			return report, errors.New("sandbox measurement duration overflows the evidence range")
		}
		samples.SandboxDurationMS += vm.DurationMS
		if vm.Status != "passed" {
			report.Rejected[proposal.ID] = vm.Status
			continue
		}
		candidate, err := guestMeasurements(vm.Output)
		if err != nil {
			return report, err
		}
		candidate.ID, candidate.ArtifactSHA256 = proposal.ID, artifact
		samples.Candidates = append(samples.Candidates, candidate)
	}
	data, err := c.checkpointedEvaluation(ctx, journal, samples)
	if err != nil {
		return report, err
	}
	var approval *experimentApproval
	if len(data) != 0 {
		approval, err = approvalFor(plan.Commit, samples, data)
		if err != nil {
			return report, err
		}
		if approval != nil {
			report.Selected = &approval.CandidateID
		}
		report.Evaluation = data
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := checkpointedReport(journal, report, approval); err != nil {
		return report, err
	}
	report.measuredFinding = measuredResearchFinding(data, samples)
	return report, nil
}

func saveJSON(name string, data any) error {
	content, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(name, append(content, '\n'), 0600)
}
