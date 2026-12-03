package main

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
	Schema     int                 `json:"schema"`
	Suite      string              `json:"suite_sha256"`
	Baseline   measuredArtifact    `json:"baseline"`
	Candidates []measuredCandidate `json:"candidates"`
}

type trialReport struct {
	Schema     int               `json:"schema"`
	Commit     string            `json:"base_commit"`
	Selected   *string           `json:"selected"`
	Evaluation json.RawMessage   `json:"evaluation"`
	Rejected   map[string]string `json:"rejected"`
}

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
	call, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	var output []byte
	var err error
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
	switch vm.Status {
	case "passed":
		if vm.OutputTruncated || vm.ExitCode == nil || *vm.ExitCode != 0 {
			return vm, errors.New("incomplete sandbox measurements")
		}
	case "failed", "timeout":
	default:
		return vm, fmt.Errorf("sandbox infrastructure reported %q", vm.Status)
	}
	return vm, nil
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
	outputDir := flags.String("out", "", "new artifact directory")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || *planPath == "" || *outputDir == "" || flags.NArg() != 0 {
		return errors.New("usage: agent-evolver experiment -config FILE -plan FILE -out NEW_DIRECTORY")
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
	report, err := config.runExperiment(ctx, plan, absolute)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

func (c trialConfig) runExperiment(ctx context.Context, plan researchPlan, out string) (trialReport, error) {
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
	if err := os.Mkdir(out, 0700); err != nil {
		return report, err
	}
	if err := saveJSON(filepath.Join(out, "plan.json"), plan); err != nil {
		return report, err
	}
	if err := writeSourceArchive(ctx, w, plan.Commit, c.ArchivePaths, filepath.Join(tmp, "raw.tar")); err != nil {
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
	baseFile := filepath.Join(out, "baseline.tar")
	baseDigest, err := rewriteArchive(filepath.Join(tmp, "raw.tar"), baseFile, nil)
	if err != nil {
		return report, err
	}
	baseline, err := c.measure(ctx, baseFile)
	if err != nil {
		return report, err
	}
	if err := saveJSON(filepath.Join(out, "baseline.vm.json"), baseline); err != nil {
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
	samples := trialSamples{Schema: 1, Suite: pin, Baseline: base.measuredArtifact}
	for i, proposal := range plan.Alternatives {
		slot := filepath.Join(out, fmt.Sprintf("candidate-%02d", i+1))
		if err := os.Mkdir(slot, 0700); err != nil {
			return report, err
		}
		diff, err := w.proposal(ctx, plan.Commit, proposal.Edits)
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			report.Rejected[proposal.ID] = "patch_preparation_failed"
			if err := saveJSON(filepath.Join(slot, "preparation.json"), map[string]string{"error": err.Error()}); err != nil {
				return report, err
			}
			continue
		}
		if err := os.WriteFile(filepath.Join(slot, "changes.patch"), []byte(diff), 0600); err != nil {
			return report, err
		}
		archive := filepath.Join(slot, "source.tar")
		artifact, err := rewriteArchive(filepath.Join(tmp, "raw.tar"), archive, proposal.Edits)
		if err != nil {
			return report, err
		}
		vm, err := c.measure(ctx, archive)
		if err != nil {
			return report, err
		}
		if err := saveJSON(filepath.Join(slot, "sandbox.json"), vm); err != nil {
			return report, err
		}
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
	if len(samples.Candidates) > 0 {
		evidence := filepath.Join(out, "samples.json")
		if err := saveJSON(evidence, samples); err != nil {
			return report, err
		}
		data, err := trustedCommand(ctx, 16<<20, c.PythonBinary, c.Evaluator, "--suite", c.Suite, "--samples", evidence)
		if err != nil {
			return report, err
		}
		approval, err := approvalFor(plan.Commit, samples, data)
		if err != nil {
			return report, err
		}
		if err := os.WriteFile(filepath.Join(out, "evaluation.json"), data, 0600); err != nil {
			return report, err
		}
		if approval != nil {
			if err := saveJSON(filepath.Join(out, "approval.json"), approval); err != nil {
				return report, err
			}
			report.Selected = &approval.CandidateID
		}
		report.Evaluation = data
	}
	return report, saveJSON(filepath.Join(out, "report.json"), report)
}

func saveJSON(name string, data any) error {
	content, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(name, append(content, '\n'), 0600)
}
