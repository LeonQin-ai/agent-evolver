package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type trialInputPins struct {
	Config        string `json:"config_sha256"`
	Plan          string `json:"plan_sha256"`
	Suite         string `json:"suite_sha256"`
	Evaluator     string `json:"evaluator_sha256"`
	PythonBinary  string `json:"python_sha256"`
	SandboxBinary string `json:"local_sandbox_binary_sha256,omitempty"`
	SandboxConfig string `json:"local_sandbox_config_sha256,omitempty"`
}

func (c trialConfig) pinTrialInputs(j *experimentJournal, plan researchPlan, suite string) error {
	config, err := json.Marshal(c)
	if err != nil {
		return err
	}
	encoded, err := experimentJSON(plan)
	if err != nil {
		return err
	}
	pins := trialInputPins{Config: sourceDigest(config), Plan: sourceDigest(encoded), Suite: suite}
	type inputPin struct {
		path   string
		digest *string
	}
	inputFiles := []inputPin{
		{c.Evaluator, &pins.Evaluator}, {c.PythonBinary, &pins.PythonBinary},
	}
	if c.SandboxURL == "" {
		inputFiles = append(inputFiles, inputPin{c.SandboxBinary, &pins.SandboxBinary})
		pins.SandboxConfig, err = experimentFileDigest(c.SandboxConfig, maxTrialToolBytes, true)
		if err != nil {
			return err
		}
	}
	for _, input := range inputFiles {
		*input.digest, err = experimentFileDigest(input.path, maxTrialToolBytes, true)
		if err != nil {
			return fmt.Errorf("pin experiment tool %s: %w", filepath.Base(input.path), err)
		}
	}
	const planFile = "plan.json"
	checkpoint, err := j.restore("S0", "inputs")
	if err != nil {
		return err
	}
	if checkpoint != nil {
		var saved trialInputPins
		if err := strictJSON(checkpoint.Payload, &saved); err != nil || saved != pins {
			return errors.New("experiment inputs changed since checkpoint S0")
		}
		return j.verify(checkpoint, planFile)
	}
	if err := writeExperimentBytes(filepath.Join(j.root, planFile), encoded); err != nil {
		return err
	}
	return j.commit("S0", "inputs", pins, planFile)
}

func publishRewrittenArchive(raw, staged, target string, edits []sourceEdit) (string, error) {
	digest, err := rewriteArchive(raw, staged, edits)
	if err != nil {
		return "", err
	}
	file, err := os.Open(staged)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return digest, publishExperimentFile(target, digest, file)
}

func checkpointedBaseline(j *experimentJournal, raw, staged string) (string, error) {
	const archive = "baseline.tar"
	cp, err := j.restore("S1", "baseline")
	if err != nil {
		return "", err
	}
	if cp != nil {
		if err := j.verify(cp, archive); err != nil {
			return "", err
		}
		return cp.Artifacts[0].SHA256, nil
	}
	digest, err := publishRewrittenArchive(raw, staged, filepath.Join(j.root, archive), nil)
	if err != nil {
		return "", err
	}
	return digest, j.commit("S1", "baseline", nil, archive)
}

type preparationResult struct {
	Error string `json:"error,omitempty"`
}

func checkpointedProposal(ctx context.Context, w workspace, j *experimentJournal, commit string, proposal sourceProposal, raw, tmp, slot string) (string, bool, error) {
	archive, patch := slot+"/source.tar", slot+"/changes.patch"
	directory := filepath.Join(j.root, slot)
	cp, err := j.restore("S2", proposal.ID)
	if err != nil {
		return "", false, err
	}
	if err := experimentDirectory(directory, true); err != nil {
		return "", false, err
	}
	if cp != nil {
		var prepared preparationResult
		if err := strictJSON(cp.Payload, &prepared); err != nil {
			return "", false, err
		}
		if prepared.Error != "" {
			if err := j.verify(cp); err != nil {
				return "", false, err
			}
			return "", true, writeExperimentJSON(filepath.Join(directory, "preparation.json"), prepared)
		}
		if err := j.verify(cp, archive, patch); err != nil {
			return "", false, err
		}
		for _, file := range cp.Artifacts {
			if file.Path == archive {
				return file.SHA256, false, nil
			}
		}
		return "", false, errors.New("experiment candidate checkpoint lacks a source archive")
	}
	diff, err := w.proposal(ctx, commit, proposal.Edits)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		prepared := preparationResult{Error: err.Error()}
		if err := j.commit("S2", proposal.ID, prepared); err != nil {
			return "", false, err
		}
		return "", true, writeExperimentJSON(filepath.Join(directory, "preparation.json"), prepared)
	}
	if err := writeExperimentBytes(filepath.Join(directory, "changes.patch"), []byte(diff)); err != nil {
		return "", false, err
	}
	digest, err := publishRewrittenArchive(raw, filepath.Join(tmp, slot+".tar"), filepath.Join(directory, "source.tar"), proposal.Edits)
	if err != nil {
		return "", false, err
	}
	return digest, false, j.commit("S2", proposal.ID, preparationResult{}, archive, patch)
}

func (c trialConfig) checkpointedMeasurement(ctx context.Context, j *experimentJournal, subject, archive, logFile, expectedArchive string) (sandboxResult, error) {
	var result sandboxResult
	cp, err := j.restore("S3", subject)
	if err != nil {
		return result, err
	}
	archivePath := filepath.Join(j.root, filepath.FromSlash(archive))
	if cp != nil {
		if err := j.verify(cp, archive); err != nil {
			return result, err
		}
		if cp.Artifacts[0].SHA256 != expectedArchive {
			return result, errors.New("experiment result does not match the prepared archive digest")
		}
		if err := strictJSON(cp.Payload, &result); err != nil {
			return result, err
		}
		if err := validateSandboxMeasurement(result); err != nil {
			return result, err
		}
	} else {
		result, err = c.measure(ctx, archivePath)
		if err != nil {
			return result, err
		}
		measuredArchive, err := experimentFileDigest(archivePath, maxArchiveBytes, false)
		if err != nil || measuredArchive != expectedArchive {
			return result, errors.New("experiment archive changed before the sandbox measurements were committed")
		}
		// Commit the complete sandbox evidence atomically. The regular output
		// file can be recreated from this exact payload after an interruption.
		if err = j.commit("S3", subject, result, archive); err != nil {
			return result, err
		}
	}
	return result, writeExperimentJSON(filepath.Join(j.root, filepath.FromSlash(logFile)), result)
}

func (c trialConfig) checkpointedEvaluation(ctx context.Context, j *experimentJournal, samples trialSamples) ([]byte, error) {
	const sampleFile, evaluationFile = "samples.json", "evaluation.json"
	cp, err := j.restore("S4", "paired_evaluation")
	if err != nil {
		return nil, err
	}
	if len(samples.Candidates) == 0 {
		if cp != nil {
			return nil, j.verify(cp)
		}
		return nil, j.commit("S4", "paired_evaluation", nil)
	}
	path := filepath.Join(j.root, sampleFile)
	if cp != nil {
		if err := j.verify(cp, sampleFile, evaluationFile); err != nil {
			return nil, err
		}
		if err := writeExperimentJSON(path, samples); err != nil {
			return nil, err
		}
		return readLimited(filepath.Join(j.root, evaluationFile), 16<<20)
	}
	if err := writeExperimentJSON(path, samples); err != nil {
		return nil, err
	}
	data, err := trustedCommand(ctx, 16<<20, c.PythonBinary, c.Evaluator, "--suite", c.Suite, "--samples", path)
	if err != nil {
		return nil, err
	}
	if err := writeExperimentBytes(filepath.Join(j.root, evaluationFile), data); err != nil {
		return nil, err
	}
	return data, j.commit("S4", "paired_evaluation", nil, sampleFile, evaluationFile)
}

func checkpointedReport(j *experimentJournal, report trialReport, approval *experimentApproval) error {
	const reportFile, approvalFile = "report.json", "approval.json"
	files := []string{reportFile}
	if approval != nil {
		files = append(files, approvalFile)
	}
	cp, err := j.restore("S5", "final_report")
	if err != nil {
		return err
	}
	if cp != nil {
		if j.sequence != j.existing {
			return errors.New("unexpected records after the final experiment checkpoint")
		}
		if err := j.verify(cp, files...); err != nil {
			return err
		}
	}
	if approval != nil {
		if err := writeExperimentJSON(filepath.Join(j.root, approvalFile), approval); err != nil {
			return err
		}
	}
	if err := writeExperimentJSON(filepath.Join(j.root, reportFile), report); err != nil {
		return err
	}
	if cp != nil {
		return nil
	}
	return j.commit("S5", "final_report", nil, files...)
}

func writeExperimentJSON(path string, value any) error {
	data, err := experimentJSON(value)
	if err != nil {
		return err
	}
	return writeExperimentBytes(path, data)
}
