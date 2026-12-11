package controlplane

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type experimentApproval struct {
	Schema           int    `json:"schema"`
	BaseCommit       string `json:"base_commit"`
	SuiteSHA256      string `json:"suite_sha256"`
	EvaluationSHA256 string `json:"evaluation_sha256"`
	BaselineSHA256   string `json:"baseline_sha256"`
	CandidateSHA256  string `json:"candidate_sha256"`
	CandidateID      string `json:"candidate_id"`
}

func qualifiedCandidate(report []byte, samples trialSamples) (*string, string, error) {
	var result struct {
		Schema     int     `json:"schema"`
		Suite      string  `json:"suite_sha256"`
		Selected   *string `json:"selected"`
		Candidates []struct {
			ID             string `json:"id"`
			Eligible       bool   `json:"eligible"`
			ArtifactSHA256 string `json:"artifact_sha256"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(report, &result); err != nil {
		return nil, "", err
	}
	if result.Schema != 1 || result.Suite != samples.Suite {
		return nil, "", errors.New("evaluator returned mismatched suite evidence")
	}
	if result.Selected == nil {
		return nil, "", nil
	}
	for _, judged := range result.Candidates {
		for _, sample := range samples.Candidates {
			if judged.ID == *result.Selected && judged.ID == sample.ID && judged.Eligible &&
				judged.ArtifactSHA256 == sample.ArtifactSHA256 && sha256ID.MatchString(judged.ArtifactSHA256) {
				return result.Selected, judged.ArtifactSHA256, nil
			}
		}
	}
	return nil, "", errors.New("evaluator selected a candidate without matching eligible evidence")
}

func approvalFor(commit string, samples trialSamples, report []byte) (*experimentApproval, error) {
	selected, digest, err := qualifiedCandidate(report, samples)
	if selected == nil || err != nil {
		return nil, err
	}
	return &experimentApproval{1, commit, samples.Suite, sourceDigest(bytes.TrimSpace(report)), samples.Baseline.ArtifactSHA256, digest, *selected}, nil
}

func runPublishCommand(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("publish-experiment", flag.ContinueOnError)
	configPath := flags.String("config", "", "trusted experiment settings")
	dir := flags.String("out", "", "completed experiment directory")
	signaturePath := flags.String("signature", "", "base64 detached approval signature")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || *dir == "" || *signaturePath == "" || flags.NArg() != 0 {
		return errors.New("usage: agent-evolver publish-experiment -config FILE -out DIRECTORY -signature FILE")
	}
	var config trialConfig
	if err := readJSONFile(*configPath, 64<<10, &config); err != nil {
		return err
	}
	if err := config.validate(); err != nil {
		return err
	}
	signed, err := readLimited(*signaturePath, 512)
	if err != nil {
		return err
	}
	releases, err := publishExperiment(ctx, config, *dir, signed, "")
	if err != nil {
		return err
	}
	if _, err := dispatchPublishedCandidate(ctx, releases.Candidate); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(releases)
}

type publishedExperiment struct {
	Baseline  string `json:"baseline_release"`
	Candidate string `json:"candidate_release"`
}

func evaluationPublicKey(registry *sourceRegistry) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.DecodeString(os.Getenv("EVOLVER_EVALUATION_PUBLIC_KEY"))
	if err != nil || len(key) != ed25519.PublicKeySize || registry.key.Public().(ed25519.PublicKey).Equal(ed25519.PublicKey(key)) {
		return nil, errors.New("EVOLVER_EVALUATION_PUBLIC_KEY must be a separate base64 Ed25519 public key")
	}
	return ed25519.PublicKey(key), nil
}

func publishExperiment(ctx context.Context, config trialConfig, dir string, signed []byte, expectedCandidate string) (publishedExperiment, error) {
	var releases publishedExperiment
	registry, err := newSourceRegistry(true)
	if err != nil {
		return releases, err
	}
	key, err := evaluationPublicKey(registry)
	if err != nil {
		return releases, err
	}
	raw, err := readLimited(filepath.Join(dir, "approval.json"), 4096)
	if err != nil {
		return releases, err
	}
	signature, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signed)))
	if err != nil || !ed25519.Verify(key, raw, signature) {
		return releases, errors.New("invalid independent experiment approval signature")
	}
	var approval experimentApproval
	if err := strictJSON(raw, &approval); err != nil {
		return releases, err
	}
	if expectedCandidate != "" && approval.CandidateID != expectedCandidate {
		return releases, errors.New("independent approval does not match the scheduled candidate")
	}
	var plan researchPlan
	if err := readJSONFile(filepath.Join(dir, "plan.json"), 16<<20, &plan); err != nil {
		return releases, err
	}
	if !commitID.MatchString(plan.Commit) {
		return releases, errors.New("invalid approved base commit")
	}
	var samples trialSamples
	samplesPath := filepath.Join(dir, "samples.json")
	if err := readJSONFile(samplesPath, 16<<20, &samples); err != nil {
		return releases, err
	}
	report, err := trustedCommand(ctx, 16<<20, config.PythonBinary, config.Evaluator, "--suite", config.Suite, "--samples", samplesPath)
	if err != nil {
		return releases, err
	}
	expected, err := approvalFor(plan.Commit, samples, report)
	if err != nil {
		return releases, err
	}
	if expected == nil || *expected != approval {
		return releases, errors.New("approval does not match the reproduced evaluation")
	}
	slot := 0
	for i, candidate := range plan.Alternatives {
		if candidate.ID == approval.CandidateID {
			if slot != 0 {
				return releases, errors.New("ambiguous candidate slot")
			}
			slot = i + 1
		}
	}
	if slot == 0 {
		return releases, errors.New("approved candidate absent from plan")
	}
	manifest := sourceManifest{Schema: 1, Kind: "source-experiment", Role: "baseline", BaseCommit: approval.BaseCommit,
		ArtifactSHA256: approval.BaselineSHA256, SuiteSHA256: approval.SuiteSHA256, EvaluationSHA256: approval.EvaluationSHA256}
	candidate := manifest
	candidate.Role, candidate.ArtifactSHA256, candidate.CandidateID = "candidate", approval.CandidateSHA256, approval.CandidateID
	candidate.BaselineSHA256 = approval.BaselineSHA256
	releases.Baseline, err = registry.publish(filepath.Join(dir, "baseline.tar"), manifest)
	if err != nil {
		return releases, err
	}
	releases.Candidate, err = registry.publish(filepath.Join(dir, fmt.Sprintf("candidate-%02d", slot), "source.tar"), candidate)
	if err != nil {
		return releases, err
	}
	return releases, nil
}

func dispatchPublishedCandidate(ctx context.Context, candidate string) (bool, error) {
	dispatched, err := dispatchGitHubRelease(ctx, candidate)
	if err != nil {
		return false, fmt.Errorf("signed candidate %s remains in the local registry after GitHub dispatch failed (%w). Retry by rerunning publish-experiment", candidate, err)
	}
	return dispatched, nil
}

func readLimited(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return data, nil
}
