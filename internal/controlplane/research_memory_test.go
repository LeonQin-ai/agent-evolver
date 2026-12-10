package controlplane

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestResearchMemoryProjectsOnlyCheckedMetrics(t *testing.T) {
	suite := strings.Repeat("1", 64)
	baseline := strings.Repeat("2", 64)
	artifact := strings.Repeat("3", 64)
	samples := trialSamples{Suite: suite, Baseline: measuredArtifact{ArtifactSHA256: baseline},
		Candidates: []measuredCandidate{{ID: "private-candidate", measuredArtifact: measuredArtifact{ArtifactSHA256: artifact}}}}
	report := []byte(`{"schema":1,"suite_sha256":"` + suite + `","selected":"private-candidate","objective":"private-request",
		"baseline":{"artifact_sha256":"` + baseline + `","metrics":{"latency_ms":{"p95":80}}},
		"candidates":[{"id":"private-candidate","artifact_sha256":"` + artifact + `","eligible":true,
		"recovery_bps":2500,"regression_bps":0,"metrics":{"latency_ms":{"p95":70}},"cases":["private-input"]}]}`)
	finding := measuredResearchFinding(report, samples)
	if finding == nil || finding.Selected == nil || finding.Selected.HistoricalRecoveryBPS != 2500 ||
		finding.Selected.BaselineP95MS != 80 || finding.Selected.CandidateP95MS != 70 ||
		finding.MeasuredCandidates != 1 || finding.EligibleCandidates != 1 || finding.EvaluationSHA256 != sourceDigest(report) {
		t.Fatalf("unexpected checked measurement: %+v", finding)
	}
	encoded, err := json.Marshal(finding)
	if err != nil || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), artifact) {
		t.Fatalf("memory leaks nonmetric experiment contents: %s %v", encoded, err)
	}
	samples.Candidates[0].ArtifactSHA256 = strings.Repeat("4", 64)
	if measuredResearchFinding(report, samples) != nil {
		t.Fatal("mismatching candidate artifact entered memory")
	}
}

func verifyDurableResearchMemory(t *testing.T, ctx context.Context, db *pgxpool.Pool) {
	t.Helper()
	worker := automaticResearch{engine: engine{db}}
	createJob := func(key string) researchJob {
		t.Helper()
		runID, err := worker.start(ctx, "manual:memory-"+key)
		if err != nil {
			t.Fatal(err)
		}
		job := researchJob{RunID: runID, Attempt: 1}
		if err := db.QueryRow(ctx, `INSERT INTO evolution_research_job(run_id,category,state,attempts)
			VALUES($1,'test','running',1) RETURNING id`, runID).Scan(&job.ID); err != nil {
			t.Fatal(err)
		}
		return job
	}
	scope := strings.Repeat("1", 64)
	other := strings.Repeat("2", 64)
	finding := researchFinding{EvaluationSHA256: strings.Repeat("3", 64), SuiteSHA256: strings.Repeat("4", 64), MeasuredCandidates: 1}
	checked := createJob("checked")
	if err := worker.finishJob(ctx, checked, "completed", "", "", nil, scope, &finding); err != nil {
		t.Fatal(err)
	}
	otherScope := createJob("other-scope")
	if err := worker.finishJob(ctx, otherScope, "completed", "", "", nil, other, &finding); err != nil {
		t.Fatal(err)
	}
	failed := createJob("failed")
	replacement := finding
	replacement.EvaluationSHA256 = strings.Repeat("5", 64)
	stale := failed
	stale.Attempt++
	if err := worker.finishJob(ctx, stale, "completed", "", "", nil, scope, &replacement); err != nil {
		t.Fatal(err)
	}
	if err := worker.finishJob(ctx, failed, "failed", "test failure", "", nil, scope, &replacement); err != nil {
		t.Fatal(err)
	}
	requesting := createJob("requesting")
	findings, err := worker.priorResearchFindings(ctx, requesting.RunID, scope)
	if err != nil || len(findings) != 1 || findings[0].EvaluationSHA256 != finding.EvaluationSHA256 {
		t.Fatalf("restart did not load only completed, scoped research: %+v %v", findings, err)
	}
	findings, err = worker.priorResearchFindings(ctx, checked.RunID, scope)
	if err != nil || len(findings) != 0 {
		t.Fatalf("history includes the current or a later run: %+v %v", findings, err)
	}
}
