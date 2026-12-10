package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

const maxResearchFindings = 6

type researchFinding struct {
	EvaluationSHA256   string                  `json:"evaluation_sha256"`
	SuiteSHA256        string                  `json:"suite_sha256"`
	MeasuredCandidates int                     `json:"measured_candidates"`
	EligibleCandidates int                     `json:"eligible_candidates"`
	Selected           *researchFindingMetrics `json:"selected,omitempty"`
}

type researchFindingMetrics struct {
	BaselineP95MS           uint64 `json:"baseline_p95_ms"`
	CandidateP95MS          uint64 `json:"candidate_p95_ms"`
	HistoricalRecoveryBPS   int    `json:"historical_recovery_bps"`
	HistoricalRegressionBPS int    `json:"historical_regression_bps"`
}

func (finding researchFinding) valid() bool {
	if !sha256ID.MatchString(finding.EvaluationSHA256) || !sha256ID.MatchString(finding.SuiteSHA256) ||
		finding.MeasuredCandidates < 1 || finding.MeasuredCandidates > 3 ||
		finding.EligibleCandidates < 0 || finding.EligibleCandidates > finding.MeasuredCandidates {
		return false
	}
	if finding.Selected == nil {
		return finding.EligibleCandidates == 0
	}
	s := finding.Selected
	return finding.EligibleCandidates > 0 && s.BaselineP95MS <= (1<<53)-1 && s.CandidateP95MS <= (1<<53)-1 &&
		s.HistoricalRecoveryBPS >= 0 && s.HistoricalRecoveryBPS <= 10000 &&
		s.HistoricalRegressionBPS >= 0 && s.HistoricalRegressionBPS <= 10000
}

func validResearchFindings(findings []researchFinding) bool {
	if len(findings) > maxResearchFindings {
		return false
	}
	seen := make(map[string]bool, len(findings))
	for _, finding := range findings {
		if !finding.valid() || seen[finding.EvaluationSHA256] {
			return false
		}
		seen[finding.EvaluationSHA256] = true
	}
	return true
}

// Persist a projection of checked evidence. Case IDs, candidate IDs, prompts,
// repository names, source paths, and diagnostics never enter this projection.
func measuredResearchFinding(report []byte, samples trialSamples) *researchFinding {
	type measuredResult struct {
		ArtifactSHA256 string `json:"artifact_sha256"`
		Metrics        struct {
			Latency struct {
				P95 *uint64 `json:"p95"`
			} `json:"latency_ms"`
		} `json:"metrics"`
	}
	var measured struct {
		Schema     int            `json:"schema"`
		Suite      string         `json:"suite_sha256"`
		Selected   *string        `json:"selected"`
		Baseline   measuredResult `json:"baseline"`
		Candidates []struct {
			measuredResult
			ID            string `json:"id"`
			Eligible      *bool  `json:"eligible"`
			RecoveryBPS   *int   `json:"recovery_bps"`
			RegressionBPS *int   `json:"regression_bps"`
		} `json:"candidates"`
	}
	if json.Unmarshal(report, &measured) != nil || measured.Schema != 1 || measured.Suite != samples.Suite ||
		measured.Baseline.ArtifactSHA256 != samples.Baseline.ArtifactSHA256 || !sha256ID.MatchString(measured.Baseline.ArtifactSHA256) ||
		len(measured.Candidates) != len(samples.Candidates) {
		return nil
	}
	artifacts := make(map[string]string, len(samples.Candidates))
	for _, sample := range samples.Candidates {
		artifacts[sample.ID] = sample.ArtifactSHA256
	}
	finding := researchFinding{EvaluationSHA256: sourceDigest(bytes.TrimSpace(report)), SuiteSHA256: measured.Suite,
		MeasuredCandidates: len(measured.Candidates)}
	for _, candidate := range measured.Candidates {
		if candidate.Eligible == nil || !sha256ID.MatchString(candidate.ArtifactSHA256) ||
			artifacts[candidate.ID] != candidate.ArtifactSHA256 {
			return nil
		}
		delete(artifacts, candidate.ID)
		if *candidate.Eligible {
			finding.EligibleCandidates++
		}
		if measured.Selected != nil && *measured.Selected == candidate.ID {
			if !*candidate.Eligible || candidate.RecoveryBPS == nil || candidate.RegressionBPS == nil ||
				measured.Baseline.Metrics.Latency.P95 == nil || candidate.Metrics.Latency.P95 == nil {
				return nil
			}
			finding.Selected = &researchFindingMetrics{
				BaselineP95MS: *measured.Baseline.Metrics.Latency.P95, CandidateP95MS: *candidate.Metrics.Latency.P95,
				HistoricalRecoveryBPS: *candidate.RecoveryBPS, HistoricalRegressionBPS: *candidate.RegressionBPS,
			}
		}
	}
	if (finding.Selected == nil) != (measured.Selected == nil) || !finding.valid() {
		return nil
	}
	return &finding
}

func (a automaticResearch) memoryScope() (string, error) {
	suite, err := experimentFileDigest(a.trial.Suite, 32<<20, true)
	if err != nil {
		return "", err
	}
	evaluator, err := experimentFileDigest(a.trial.Evaluator, maxTrialToolBytes, true)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Trial     trialConfig
		Research  researchConfig
		Suite     string
		Evaluator string
	}{a.trial, a.research, suite, evaluator})
	return sourceDigest(data), err
}

func (a automaticResearch) priorResearchFindings(ctx context.Context, runID int64, scope string) ([]researchFinding, error) {
	rows, err := a.db.Query(ctx, `SELECT m.finding,m.evaluation_sha256
		FROM evolution_research_memory m JOIN evolution_research_job j USING(run_id)
		WHERE m.scope_sha256=$1 AND m.run_id<$2 AND j.state='completed'
		ORDER BY m.run_id DESC LIMIT $3`, scope, runID, maxResearchFindings)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (researchFinding, error) {
		var raw []byte
		var id string
		if err := row.Scan(&raw, &id); err != nil {
			return researchFinding{}, err
		}
		var finding researchFinding
		if err := strictJSON(raw, &finding); err != nil || !finding.valid() || finding.EvaluationSHA256 != id {
			return researchFinding{}, errors.New("invalid stored research finding")
		}
		return finding, nil
	})
}
