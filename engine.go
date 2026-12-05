package main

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
	ID              string `json:"id"`
	Category        string `json:"category"`
	Succeeded       bool   `json:"succeeded"`
	RetrySucceeded  *bool  `json:"retry_succeeded,omitempty"`
	TrustedEvidence bool   `json:"trusted_evidence,omitempty"`
	Operation       string `json:"operation,omitempty"`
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
	{"learn", []string{"research", "capability"}},
	{"strategy_shadow", []string{"collect", "diagnose", "meta", "learn"}},
}

type engine struct{ db *pgxpool.Pool }

func (e engine) start(ctx context.Context, key string) (int64, error) {
	return e.enqueue(ctx, key, 0)
}

func (e engine) enqueue(ctx context.Context, key string, priority int16) (int64, error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO evolution_run(trigger_key,priority,strategy_revision,strategy_generation)
		SELECT $1,$2,revision,generation FROM evolution_strategy_channel WHERE name='discovery'
        ON CONFLICT DO NOTHING RETURNING id`, key, priority).Scan(&id)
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

	// All handlers are local and bounded. The run lock and task result share
	// one transaction, so disconnects leave the task eligible for retry.
	var id int64
	var trigger string
	var cutoff time.Time
	var pin strategyPin
	err = tx.QueryRow(ctx, `SELECT r.id,r.trigger_key,r.created_at,r.strategy_revision,r.strategy_generation,s.min_failures
		FROM evolution_run r JOIN evolution_strategy s ON s.revision=r.strategy_revision
        WHERE r.completed_at IS NULL AND r.cancelled_at IS NULL
        ORDER BY r.priority DESC,r.id FOR UPDATE OF r SKIP LOCKED LIMIT 1`).
		Scan(&id, &trigger, &cutoff, &pin.Revision, &pin.Generation, &pin.Threshold)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var name string
	var inputs []byte
	err = tx.QueryRow(ctx, `
        SELECT t.name, COALESCE((SELECT jsonb_object_agg(d.name,d.result)
            FROM evolution_task d WHERE d.run_id=t.run_id AND d.name=ANY(t.dependencies)), '{}'::jsonb)
        FROM evolution_task t
        WHERE t.run_id=$1 AND t.state='pending' AND NOT EXISTS (
            SELECT 1 FROM unnest(t.dependencies) AS dep(name)
            WHERE NOT EXISTS (SELECT 1 FROM evolution_task d
                WHERE d.run_id=t.run_id AND d.name=dep.name AND d.state='completed'))
        ORDER BY t.name LIMIT 1`, id).Scan(&name, &inputs)
	if err != nil {
		return false, fmt.Errorf("run %d has no runnable task: %w", id, err)
	}
	if err := recordRunProgress(ctx, tx, id, "task", name, "started", 0); err != nil {
		return false, err
	}

	var result any
	if name == "collect" {
		rows, err := tx.Query(ctx, `SELECT id, category, succeeded, retry_succeeded, trusted_evidence, operation
            FROM evolution_trace WHERE received_at <= $1
            ORDER BY received_at DESC, id LIMIT 2000`, cutoff)
		if err != nil {
			return false, err
		}
		evidence, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trace])
		if err != nil {
			return false, err
		}
		result = evidence
	} else {
		if name == "strategy_shadow" {
			result, err = rehearseStrategy(ctx, tx, id, pin, inputs)
		} else {
			result, err = executePinned(name, inputs, pin.Threshold)
		}
		if err != nil {
			return false, err
		}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	if lesson, ok := result.(*verifiedLesson); ok && lesson != nil {
		_, err := tx.Exec(ctx, `INSERT INTO evolution_lesson(run_id, category, lesson)
			VALUES ($1,$2,$3) ON CONFLICT (run_id) DO NOTHING`, id, lesson.Category, data)
		if err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE evolution_task SET state='completed', result=$3, completed_at=now()
        WHERE run_id=$1 AND name=$2`, id, name, data)
	if err != nil {
		return false, err
	}
	completed, err := tx.Exec(ctx, `UPDATE evolution_run SET completed_at=now() WHERE id=$1
        AND NOT EXISTS (SELECT 1 FROM evolution_task WHERE run_id=$1 AND state='pending')`, id)
	if err != nil {
		return false, err
	}
	if localRetry != nil && completed.RowsAffected() == 1 && isDailyRetryRun(trigger) {
		if err := activateLocalRetry(ctx, tx, id, localRetry); err != nil {
			return false, fmt.Errorf("activate local retry for run %d: %w", id, err)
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
			if ok && holdout(t.ID) && t.RetrySucceeded != nil {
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
			if candidate.Observed >= 3 && candidate.Recovered*2 > candidate.Observed &&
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
		for _, finding := range input.Research {
			if finding.Category == input.Capability.Category {
				return &verifiedLesson{finding.Category, finding.Evidence, input.Capability.Evaluation}, nil
			}
		}
		return nil, errors.New("selected capability missing research evidence")
	default:
		return nil, fmt.Errorf("unknown task %q", name)
	}
}
