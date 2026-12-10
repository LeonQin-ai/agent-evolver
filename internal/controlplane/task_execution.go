package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// The savepoint isolates a failed node from its retry record. Connection
// loss still rolls back the whole claim and leaves it available for recovery.
func executeTaskAttempt(ctx context.Context, tx pgx.Tx, id int64, name string, cutoff time.Time,
	pin strategyPin, inputs []byte, timeout time.Duration,
) ([]byte, *verifiedLesson, error, error) {
	node, err := tx.Begin(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer node.Rollback(ctx)
	// Use the database timeout as well as the enclosing worker deadline. The
	// database can cancel a query without discarding the parent transaction.
	if _, err := node.Exec(ctx, `SELECT set_config('statement_timeout',$1,true)`, strconv.FormatInt(timeout.Milliseconds(), 10)); err != nil {
		return nil, nil, nil, err
	}
	result, taskErr := executeNode(ctx, node, id, name, cutoff, pin, inputs)
	var data []byte
	if taskErr == nil {
		data, taskErr = json.Marshal(result)
	}
	if taskErr != nil {
		if err := node.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			return nil, nil, nil, err
		}
		return nil, nil, taskErr, nil
	}
	if _, err := node.Exec(ctx, `SET LOCAL statement_timeout=0`); err != nil {
		return nil, nil, nil, err
	}
	if err := node.Commit(ctx); err != nil {
		return nil, nil, nil, err
	}
	lesson, _ := result.(*verifiedLesson)
	return data, lesson, nil, nil
}

func executeNode(ctx context.Context, tx pgx.Tx, id int64, name string, cutoff time.Time, pin strategyPin, inputs []byte) (any, error) {
	switch name {
	case "collect":
		rows, err := tx.Query(ctx, `SELECT id,category,succeeded,retry_succeeded,trusted_evidence,operation,metrics
			FROM evolution_trace WHERE received_at<=$1 ORDER BY received_at DESC,id LIMIT 2000`, cutoff)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowToStructByPos[trace])
	case "strategy_shadow":
		return rehearseStrategy(ctx, tx, id, pin, inputs)
	default:
		return executePinned(name, inputs, pin.Threshold)
	}
}

func persistTaskFailure(ctx context.Context, tx pgx.Tx, runID int64, name string, attempt, maxAttempts int) error {
	if err := recordRunProgress(ctx, tx, runID, "task", name, "failed", attempt); err != nil {
		return err
	}
	if attempt < maxAttempts {
		return updateTaskRetry(ctx, tx, runID, name, attempt)
	}
	if _, err := tx.Exec(ctx, `UPDATE evolution_task SET attempts=$3,state='failed' WHERE run_id=$1 AND name=$2`, runID, name, attempt); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE evolution_run SET failed_at=clock_timestamp(),failure_reason='task_attempts' WHERE id=$1`, runID)
	return err
}

func updateTaskRetry(ctx context.Context, tx pgx.Tx, runID int64, name string, attempt int) error {
	_, err := tx.Exec(ctx, `UPDATE evolution_task SET attempts=$3,retry_at=clock_timestamp()+make_interval(secs=>$4)
		WHERE run_id=$1 AND name=$2`, runID, name, attempt, float64(int(1)<<uint(attempt)))
	return err
}
