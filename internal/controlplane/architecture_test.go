package controlplane

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArchitectureDecisionRequiresMeasuredAlternatives(t *testing.T) {
	base := strings.Repeat("a", 40)
	selected := "second"
	prior := researchFinding{EvaluationSHA256: strings.Repeat("e", 64), SuiteSHA256: strings.Repeat("d", 64), MeasuredCandidates: 1}
	plan := researchPlan{Commit: base, Objective: "Compare two bounded scheduler changes", Alternatives: []sourceProposal{
		{ID: "first", Rationale: "Preserve existing queues"}, {ID: "second", Rationale: "Reduce claim contention"},
	}, PriorFindings: []researchFinding{prior}}
	newReport := func(count int) trialReport {
		options := []map[string]any{
			{"id": "second", "artifact_sha256": strings.Repeat("b", 64), "eligible": true},
			{"id": "first", "artifact_sha256": strings.Repeat("c", 64), "eligible": false},
		}
		evaluation, err := json.Marshal(map[string]any{"selected": selected, "suite_sha256": strings.Repeat("d", 64),
			"baseline": map[string]any{"artifact_sha256": strings.Repeat("a", 64)}, "candidates": options[:count]})
		if err != nil {
			t.Fatal(err)
		}
		return trialReport{Commit: base, Selected: &selected, Evaluation: evaluation}
	}
	for _, count := range []int{1, 2} {
		out := t.TempDir()
		if err := recordArchitectureDecision(out, plan, newReport(count)); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(filepath.Join(out, "architecture-decision.json"))
		if err != nil {
			t.Fatal(err)
		}
		var decision architectureDecision
		if err := json.Unmarshal(body, &decision); err != nil {
			t.Fatal(err)
		}
		if len(decision.Alternatives) != 2 || (count == 2) != (decision.Selected != nil) {
			t.Fatalf("wrong ADR state with %d measured alternatives: %s", count, body)
		}
		if len(decision.PriorFindings) != 1 || decision.PriorFindings[0].EvaluationSHA256 != prior.EvaluationSHA256 {
			t.Fatalf("ADR did not pin its prior finding: %s", body)
		}
	}
}
