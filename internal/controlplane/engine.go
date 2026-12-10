package controlplane

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type trace struct {
	ID              string        `json:"id"`
	Category        string        `json:"category"`
	Succeeded       bool          `json:"succeeded"`
	RetrySucceeded  *bool         `json:"retry_succeeded,omitempty"`
	TrustedEvidence bool          `json:"trusted_evidence,omitempty"`
	Operation       string        `json:"operation,omitempty"`
	Metrics         *traceMetrics `json:"metrics,omitempty"`
}

type node struct {
	name string
	deps []string
}

var workflow = []node{
	{"collect", []string{}},
	{"diagnose", []string{"collect"}},
	{"research", []string{"collect", "diagnose"}},
	{"meta", []string{"collect", "diagnose"}},
	{"propose", []string{"diagnose", "research", "meta"}},
	{"evaluate", []string{"collect", "propose"}},
	{"select", []string{"evaluate"}},
	{"capability", []string{"select"}},
	{"learn", []string{"collect", "capability"}},
	{"strategy_shadow", []string{"collect", "diagnose", "meta", "learn"}},
}

type engine struct{ db *pgxpool.Pool }

func (e engine) start(ctx context.Context, key string) (int64, error) {
	return e.enqueue(ctx, key, 0)
}

func (e engine) enqueue(ctx context.Context, key string, priority int16) (int64, error) {
	budget, err := readRunBudget()
	if err != nil {
		return 0, err
	}
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO evolution_run(trigger_key,priority,strategy_revision,strategy_generation,
		budget_deadline,budget_max_candidates,budget_max_sandboxes,budget_max_archive_bytes)
		SELECT $1,$2,revision,generation,clock_timestamp()+make_interval(secs=>$3),$4,$5,$6
		FROM evolution_strategy_channel WHERE name='discovery'
        ON CONFLICT DO NOTHING RETURNING id`, key, priority, float64(budget.seconds), budget.candidates,
		budget.sandboxes, budget.archiveBytes).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, "SELECT id FROM evolution_run WHERE trigger_key=$1", key).Scan(&id)
	} else if err == nil {
		for _, task := range workflow {
			_, err = tx.Exec(ctx, "INSERT INTO evolution_task(run_id,name,dependencies) VALUES ($1,$2,$3)", id, task.name, task.deps)
			if err != nil {
				return 0, err
			}
		}
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit(ctx)
}

func (e engine) step(ctx context.Context) (bool, error) {
	return e.stepWithLocalRelease(ctx, nil)
}

func (e engine) stepWithLocalRelease(ctx context.Context, localRetry ed25519.PrivateKey) (bool, error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	expired, err := tx.Exec(ctx, expireRunBudget)
	if err != nil {
		return false, err
	}
	if expired.RowsAffected() != 0 {
		return true, tx.Commit(ctx)
	}

	// Claim an individual ready node so independent nodes in the same run
	// can proceed. Disconnecting rolls back the node and releases the claim.
	var id int64
	var trigger, name string
	var inputs []byte
	var cutoff, startedAt, deadline time.Time
	var attempts, maxAttempts, timeoutMS int
	var pin strategyPin
	err = tx.QueryRow(ctx, `SELECT r.id,r.trigger_key,r.created_at,r.strategy_revision,r.strategy_generation,s.min_failures,
		t.name,COALESCE((SELECT jsonb_object_agg(d.name,d.result) FROM evolution_task d
			WHERE d.run_id=t.run_id AND d.name=ANY(t.dependencies)), '{}'::jsonb),clock_timestamp(),
		t.attempts,t.max_attempts,t.timeout_ms,r.budget_deadline
		FROM evolution_task t JOIN evolution_run r ON r.id=t.run_id
		JOIN evolution_strategy s ON s.revision=r.strategy_revision
		WHERE t.state='pending' AND t.retry_at<=clock_timestamp()
		AND r.completed_at IS NULL AND r.cancelled_at IS NULL AND r.failed_at IS NULL
		AND r.budget_deadline>clock_timestamp()
		AND NOT EXISTS (SELECT 1 FROM unnest(t.dependencies) AS dep(name)
			WHERE NOT EXISTS (SELECT 1 FROM evolution_task d
				WHERE d.run_id=t.run_id AND d.name=dep.name AND d.state='completed'))
		ORDER BY r.priority DESC,r.id,t.name FOR NO KEY UPDATE OF t SKIP LOCKED LIMIT 1`).
		Scan(&id, &trigger, &cutoff, &pin.Revision, &pin.Generation, &pin.Threshold, &name, &inputs, &startedAt,
			&attempts, &maxAttempts, &timeoutMS, &deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	attempt := attempts + 1
	timeout := min(time.Duration(timeoutMS)*time.Millisecond, deadline.Sub(startedAt))
	if timeout < time.Millisecond {
		return true, nil
	}
	data, lesson, taskErr, err := executeTaskAttempt(ctx, tx, id, name, cutoff, pin, inputs, timeout)
	if err != nil {
		return false, err
	}
	// Serialize finalization, not computation. This lock also orders result
	// commits against cancellation, while remaining compatible with the
	// foreign-key locks acquired by concurrent nodes' progress events.
	var stopped bool
	var currentTime time.Time
	if err := tx.QueryRow(ctx, `SELECT cancelled_at IS NOT NULL OR failed_at IS NOT NULL,clock_timestamp() FROM evolution_run
		WHERE id=$1 FOR NO KEY UPDATE`, id).Scan(&stopped, &currentTime); err != nil {
		return false, err
	}
	remaining := deadline.Sub(currentTime)
	if stopped || remaining <= 0 {
		return true, nil
	}
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	if err := recordRunProgressAt(ctx, tx, id, "task", name, "started", attempt, &startedAt); err != nil {
		return false, err
	}
	if taskErr != nil {
		if err := persistTaskFailure(ctx, tx, id, name, attempt, maxAttempts); err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	}
	if lesson != nil {
		_, err := tx.Exec(ctx, `INSERT INTO evolution_lesson(run_id, category, lesson, proof_version)
			VALUES ($1,$2,$3,1) ON CONFLICT (run_id) DO NOTHING`, id, lesson.Category, data)
		if err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE evolution_task SET state='completed', result=$3, completed_at=clock_timestamp(),attempts=$4
        WHERE run_id=$1 AND name=$2`, id, name, data, attempt)
	if err != nil {
		return false, err
	}
	completed, err := tx.Exec(ctx, `UPDATE evolution_run SET completed_at=clock_timestamp() WHERE id=$1
        AND NOT EXISTS (SELECT 1 FROM evolution_task WHERE run_id=$1 AND state='pending')`, id)
	if err != nil {
		return false, err
	}
	if localRetry != nil && completed.RowsAffected() == 1 && isDailyRetryRun(trigger) {
		if err := reconcileLocalRetry(ctx, tx, id, localRetry); err != nil {
			return false, fmt.Errorf("reconcile local retry for run %d: %w", id, err)
		}
	}
	return true, tx.Commit(ctx)
}

type evaluation struct {
	Category  string `json:"category"`
	Observed  int    `json:"observed"`
	Recovered int    `json:"recovered"`
}

type selection struct {
	Candidate *evaluation `json:"candidate"`
	Action    string      `json:"action"`
}

type hypothesis struct {
	Category  string   `json:"category"`
	Question  string   `json:"question"`
	Baseline  string   `json:"baseline"`
	Treatment string   `json:"treatment"`
	Evidence  []string `json:"evidence"`
}

func holdout(id string) bool { return sha256.Sum256([]byte(id))[0] < 86 }

func isTrustedHoldout(row trace) bool {
	return row.TrustedEvidence && !row.Succeeded && row.RetrySucceeded != nil && holdout(row.ID)
}

func replayEvaluation(rows []trace, category string) (evaluation, []string) {
	result := evaluation{Category: category}
	var evidence []string
	for _, row := range rows {
		if row.Category != category || !isTrustedHoldout(row) {
			continue
		}
		result.Observed++
		if *row.RetrySucceeded {
			result.Recovered++
		}
		evidence = append(evidence, row.ID)
	}
	sort.Strings(evidence)
	return result, evidence
}

func (report evaluation) qualified() bool {
	return report.Observed >= 3 && report.Recovered*2 > report.Observed
}

func execute(name string, data []byte) (any, error) {
	return executePinned(name, data, 2)
}

func executePinned(name string, data []byte, threshold int) (any, error) {
	var input struct {
		Collect    []trace           `json:"collect"`
		Diagnose   map[string]int    `json:"diagnose"`
		Research   []hypothesis      `json:"research"`
		Meta       *metaResult       `json:"meta"`
		Propose    []string          `json:"propose"`
		Evaluate   []evaluation      `json:"evaluate"`
		Select     selection         `json:"select"`
		Capability *capabilityBundle `json:"capability"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return nil, err
	}
	switch name {
	case "diagnose":
		failures := map[string]int{}
		for _, t := range input.Collect {
			if strategyTraining(t.ID) && !t.Succeeded {
				failures[t.Category]++
			}
		}
		return failures, nil
	case "research":
		sources := make(map[string][]string, len(input.Diagnose))
		for _, t := range input.Collect {
			if strategyTraining(t.ID) && !t.Succeeded && input.Diagnose[t.Category] >= 2 {
				sources[t.Category] = append(sources[t.Category], t.ID)
			}
		}
		report := make([]hypothesis, 0, len(sources))
		for category, evidence := range sources {
			report = append(report, hypothesis{
				Category:  category,
				Question:  "Can one retry recover this repeated failure on an idempotent operation?",
				Baseline:  "end after the initial failure",
				Treatment: "retry once when the caller has verified idempotency",
				Evidence:  evidence,
			})
		}
		sort.Slice(report, func(i, j int) bool { return report[i].Category < report[j].Category })
		return report, nil
	case "meta":
		return compareDiscoveryPolicies(input.Collect, input.Diagnose, threshold), nil
	case "propose":
		categories := []string{}
		if input.Research != nil {
			for _, finding := range input.Research {
				if input.Meta == nil || len(finding.Evidence) >= input.Meta.MinFailures {
					categories = append(categories, finding.Category)
				}
			}
			return categories, nil
		}
		// Existing runs can resume using their original dependency graph.
		for category, count := range input.Diagnose {
			if count >= threshold {
				categories = append(categories, category)
			}
		}
		sort.Strings(categories)
		return categories, nil
	case "evaluate":
		results := make([]evaluation, len(input.Propose))
		indices := make(map[string]int, len(input.Propose))
		for i, category := range input.Propose {
			results[i].Category = category
			indices[category] = i
		}
		for _, t := range input.Collect {
			i, ok := indices[t.Category]
			if ok && isTrustedHoldout(t) {
				results[i].Observed++
				if *t.RetrySucceeded {
					results[i].Recovered++
				}
			}
		}
		return results, nil
	case "select":
		var selected *evaluation
		for _, candidate := range input.Evaluate {
			if candidate.qualified() &&
				(selected == nil || candidate.Recovered*selected.Observed > selected.Recovered*candidate.Observed) {
				selected = &candidate
			}
		}
		return selection{selected, "review_only"}, nil
	case "capability":
		if input.Select.Candidate == nil {
			return nil, nil
		}
		return newCapability(*input.Select.Candidate), nil
	case "learn":
		if input.Capability == nil {
			return nil, nil
		}
		replay, evidence := replayEvaluation(input.Collect, input.Capability.Category)
		if !replay.qualified() || replay != input.Capability.Evaluation {
			return nil, nil
		}
		return &verifiedLesson{replay.Category, evidence, replay}, nil
	default:
		return nil, fmt.Errorf("unknown task %q", name)
	}
}
