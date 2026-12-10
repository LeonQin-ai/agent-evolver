package controlplane

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

type strategyPin struct {
	Revision   int64 `json:"revision"`
	Generation int64 `json:"generation"`
	Threshold  int   `json:"min_failures"`
}

type strategyShadow struct {
	Baseline       strategyPin `json:"baseline"`
	Challenger     int         `json:"challenger"`
	Action         string      `json:"action"`
	Evidence       []string    `json:"evidence,omitempty"`
	Gain           int         `json:"net_recovery_gain,omitempty"`
	LostRecoveries int         `json:"lost_recoveries,omitempty"`
	ActiveRevision int64       `json:"active_revision"`
}

func strategyAudit(id string) bool {
	hash := sha256.Sum256([]byte(id))
	return hash[0] >= 86 && hash[1] < 64
}

func strategyTraining(id string) bool {
	return !holdout(id) && !strategyAudit(id)
}

func validThreshold(value int) bool {
	return value == 2 || value == 3 || value == 5
}

func rehearseStrategy(ctx context.Context, tx pgx.Tx, run int64, pin strategyPin, data []byte) (strategyShadow, error) {
	var input struct {
		Collect  []trace        `json:"collect"`
		Diagnose map[string]int `json:"diagnose"`
		Meta     metaResult     `json:"meta"`
	}
	result := strategyShadow{Baseline: pin, ActiveRevision: pin.Revision, Action: "unchanged"}
	if err := json.Unmarshal(data, &input); err != nil {
		return result, err
	}
	result.Challenger = input.Meta.Challenger
	if input.Meta.MinFailures != pin.Threshold || !validThreshold(result.Challenger) || result.Challenger == pin.Threshold {
		return result, nil
	}
	var active, generation int64
	var frozen bool
	err := tx.QueryRow(ctx, `SELECT revision,generation,frozen FROM evolution_strategy_channel
        WHERE name='discovery' FOR UPDATE`).Scan(&active, &generation, &frozen)
	if err != nil {
		return result, err
	}
	result.ActiveRevision = active
	if active != pin.Revision || generation != pin.Generation {
		result.Action = "stale_baseline"
		return result, nil
	}
	if frozen {
		result.Action = "frozen"
		return result, nil
	}
	ids := make([]string, 0, len(input.Collect))
	affected := make(map[string]trace)
	for _, row := range input.Collect {
		count := input.Diagnose[row.Category]
		if !row.TrustedEvidence || row.RetrySucceeded == nil || !strategyAudit(row.ID) ||
			(count >= pin.Threshold) == (count >= result.Challenger) {
			continue
		}
		ids = append(ids, row.ID)
		affected[row.ID] = row
	}
	const minimumEvidence = 8
	available, err := tx.Query(ctx, `SELECT t.id FROM evolution_trace t WHERE t.id=ANY($1) AND t.trusted_evidence
        AND NOT EXISTS (SELECT 1 FROM evolution_strategy_consumed c WHERE c.trace_id=t.id) ORDER BY t.id`, ids)
	if err != nil {
		return result, err
	}
	evidence, err := pgx.CollectRows(available, pgx.RowTo[string])
	if err != nil {
		return result, err
	}
	if len(evidence) < minimumEvidence {
		result.Action = "insufficient_fresh_evidence"
		return result, nil
	}
	result.Evidence = evidence
	for _, id := range evidence {
		row := affected[id]
		added := input.Diagnose[row.Category] >= result.Challenger
		if *row.RetrySucceeded && !added {
			result.LostRecoveries++
		}
		if *row.RetrySucceeded == added {
			result.Gain++
		} else {
			result.Gain--
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO evolution_strategy_consumed(trace_id,run_id) SELECT id,$2 FROM unnest($1::text[]) id`, evidence, run)
	if err != nil {
		return result, err
	}
	if result.Gain < 3 || result.LostRecoveries != 0 {
		result.Action = "rejected"
		return result, nil
	}
	result.ActiveRevision, result.Action = run, "promoted"
	report, err := json.Marshal(result)
	if err != nil {
		return result, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO evolution_strategy(revision,parent_revision,min_failures,report) VALUES ($1,$2,$3,$4)`,
		run, pin.Revision, int16(result.Challenger), report)
	if err != nil {
		return result, err
	}
	err = recordStrategyChange(ctx, tx, pin.Generation, pin.Revision, run, false, "promote")
	return result, err
}

func recordStrategyChange(ctx context.Context, tx pgx.Tx, generation, from, next int64, frozen bool, action string) error {
	_, err := tx.Exec(ctx, `UPDATE evolution_strategy_channel SET revision=$1,generation=$2,frozen=$3 WHERE name='discovery'`,
		next, generation+1, frozen)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO evolution_strategy_event(generation,from_revision,to_revision,action) VALUES ($1,$2,$3,$4)`,
		generation+1, from, next, action)
	return err
}

func (e engine) strategyStatus(w http.ResponseWriter, req *http.Request) {
	var data []byte
	err := e.db.QueryRow(req.Context(), `SELECT jsonb_build_object('revision',c.revision,'generation',c.generation,
        'frozen',c.frozen,'min_failures',s.min_failures,'report',s.report,
        'events',(SELECT COALESCE(jsonb_agg(to_jsonb(x) ORDER BY x.generation DESC),'[]'::jsonb)
            FROM (SELECT * FROM evolution_strategy_event ORDER BY generation DESC LIMIT 100) x))
        FROM evolution_strategy_channel c JOIN evolution_strategy s ON s.revision=c.revision WHERE c.name='discovery'`).Scan(&data)
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}

var errStrategyConflict = errors.New("strategy generation changed or requested transition is unavailable")

func (e engine) changeStrategy(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Expected *int64 `json:"expected_generation"`
		}
		if !decode(w, req, &body) {
			return
		}
		if body.Expected == nil || *body.Expected < 0 {
			http.Error(w, "expected_generation required", http.StatusBadRequest)
			return
		}
		ctx := req.Context()
		err := pgx.BeginFunc(ctx, e.db, func(tx pgx.Tx) error {
			var current, generation int64
			var parent *int64
			var frozen bool
			err := tx.QueryRow(ctx, `SELECT c.revision,c.generation,c.frozen,s.parent_revision
                FROM evolution_strategy_channel c JOIN evolution_strategy s ON s.revision=c.revision
                WHERE c.name='discovery' FOR UPDATE OF c`).Scan(&current, &generation, &frozen, &parent)
			if err != nil {
				return err
			}
			if generation != *body.Expected {
				return errStrategyConflict
			}
			switch action {
			case "rollback":
				if parent == nil {
					return errStrategyConflict
				}
				return recordStrategyChange(ctx, tx, generation, current, *parent, true, action)
			case "resume":
				if !frozen {
					return errStrategyConflict
				}
				return recordStrategyChange(ctx, tx, generation, current, current, false, action)
			default:
				return errStrategyConflict
			}
		})
		if errors.Is(err, errStrategyConflict) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if err != nil {
			dbError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]int64{"generation": *body.Expected + 1})
	}
}
