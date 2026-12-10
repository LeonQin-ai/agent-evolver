package controlplane

import (
	"encoding/json"
	"errors"
	"path/filepath"
)

type architectureOption struct {
	ID             string   `json:"id"`
	Rationale      string   `json:"rationale"`
	Files          []string `json:"files"`
	ArtifactSHA256 string   `json:"artifact_sha256,omitempty"`
	State          string   `json:"state"`
}

type architectureDecision struct {
	Schema           int                  `json:"schema"`
	State            string               `json:"state"`
	Objective        string               `json:"objective"`
	BaseCommit       string               `json:"base_commit"`
	EvaluationSHA256 string               `json:"evaluation_sha256,omitempty"`
	BaselineSHA256   string               `json:"baseline_sha256,omitempty"`
	SuiteSHA256      string               `json:"suite_sha256,omitempty"`
	References       []string             `json:"references"`
	PriorFindings    []researchFinding    `json:"prior_findings,omitempty"`
	Alternatives     []architectureOption `json:"alternatives"`
	Selected         *string              `json:"selected"`
}

// The selected design, if any, comes from reproduced measurements. The ADR
// remains a candidate record and cannot grant approval or release authority.
func recordArchitectureDecision(out string, plan researchPlan, experiment trialReport) error {
	if len(plan.Alternatives) < 2 || plan.Commit != experiment.Commit {
		return errors.New("architecture decision requires matching compared alternatives")
	}
	record := architectureDecision{Schema: 1, State: "no_qualified_comparison", Objective: plan.Objective, BaseCommit: plan.Commit,
		References: append([]string{}, plan.References...), PriorFindings: plan.PriorFindings}
	var evaluation struct {
		SuiteSHA256 string `json:"suite_sha256"`
		Baseline    struct {
			ArtifactSHA256 string `json:"artifact_sha256"`
		} `json:"baseline"`
		Selected   *string `json:"selected"`
		Candidates []struct {
			ID             string `json:"id"`
			ArtifactSHA256 string `json:"artifact_sha256"`
			Eligible       bool   `json:"eligible"`
		} `json:"candidates"`
	}
	if len(experiment.Evaluation) != 0 {
		if err := json.Unmarshal(experiment.Evaluation, &evaluation); err != nil {
			return err
		}
		if !sha256ID.MatchString(evaluation.SuiteSHA256) || !sha256ID.MatchString(evaluation.Baseline.ArtifactSHA256) {
			return errors.New("architecture evaluation is missing artifact provenance")
		}
		record.EvaluationSHA256 = sourceDigest(experiment.Evaluation)
		record.BaselineSHA256 = evaluation.Baseline.ArtifactSHA256
		record.SuiteSHA256 = evaluation.SuiteSHA256
	}
	measured := make(map[string]architectureOption, len(evaluation.Candidates))
	for _, result := range evaluation.Candidates {
		if !sha256ID.MatchString(result.ArtifactSHA256) || measured[result.ID].ID != "" {
			return errors.New("architecture evaluation has invalid candidate provenance")
		}
		state := "rejected"
		if result.Eligible {
			state = "eligible"
		}
		measured[result.ID] = architectureOption{ID: result.ID, ArtifactSHA256: result.ArtifactSHA256, State: state}
	}
	validOptions := 0
	for _, candidate := range plan.Alternatives {
		option, ok := measured[candidate.ID]
		if ok {
			validOptions++
		} else {
			option = architectureOption{ID: candidate.ID, State: "not_measured"}
		}
		option.Rationale = candidate.Rationale
		for _, edit := range candidate.Edits {
			option.Files = append(option.Files, edit.Path)
		}
		record.Alternatives = append(record.Alternatives, option)
	}
	if validOptions >= 2 && experiment.Selected != nil && evaluation.Selected != nil &&
		*experiment.Selected == *evaluation.Selected && measured[*experiment.Selected].State == "eligible" {
		record.Selected = experiment.Selected
		record.State = "candidate_pending_independent_approval"
	}
	return writeExperimentJSON(filepath.Join(out, "architecture-decision.json"), record)
}
