package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const fileReadRetryOperation = "file_read_retry"
const minimumLocalRetryHoldout = 4

func automaticLocalRetryKey(setting string, key ed25519.PrivateKey, operator, evidence string) (ed25519.PrivateKey, error) {
	switch setting {
	case "", "0":
		return nil, nil
	case "1":
		if len(key) == ed25519.PrivateKeySize && len(operator) >= 32 && len(evidence) >= 32 && operator != evidence {
			return key, nil
		}
		return nil, errors.New("EVOLVER_AUTO_LOCAL_RETRY requires a release signing key, operator token and distinct evidence token")
	default:
		return nil, errors.New("EVOLVER_AUTO_LOCAL_RETRY must be 0 or 1")
	}
}

func isDailyRetryRun(trigger string) bool {
	date, ok := strings.CutPrefix(trigger, "daily:")
	_, err := time.Parse(time.DateOnly, date)
	return ok && err == nil
}

// Activate only once on a pristine local channel. The worker and manual
// operator take the same channel lock, so rollback never gets undone by a
// later daily run. The publication shares the run-completion transaction.
func activateLocalRetry(ctx context.Context, tx pgx.Tx, runID int64, key ed25519.PrivateKey) error {
	type measuredPair struct {
		ID        string
		Recovered bool
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT t.id, t.retry_succeeded
		FROM evolution_task c CROSS JOIN LATERAL jsonb_to_recordset(
			CASE WHEN jsonb_typeof(c.result)='array' THEN c.result ELSE '[]'::jsonb END) AS p(
			id text, category text, operation text, succeeded boolean, retry_succeeded boolean, trusted_evidence boolean)
		JOIN evolution_trace t ON t.id=p.id AND t.retry_succeeded=p.retry_succeeded
		WHERE c.run_id=$1 AND c.name='collect' AND c.state='completed'
		AND p.operation=$2 AND t.operation=$2 AND p.category='tool' AND t.category='tool'
		AND NOT p.succeeded AND NOT t.succeeded AND p.trusted_evidence AND t.trusted_evidence
		ORDER BY t.id`, runID, fileReadRetryOperation)
	if err != nil {
		return err
	}
	pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[measuredPair])
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		if !holdout(pair.ID) {
			continue
		}
		if !pair.Recovered {
			return nil
		}
		ids = append(ids, pair.ID)
	}
	if len(ids) < minimumLocalRetryHoldout {
		return nil
	}
	var current *string
	if err := tx.QueryRow(ctx, `SELECT release_id FROM capability_channel WHERE name='local' FOR UPDATE`).Scan(&current); err != nil || current != nil {
		return err
	}
	// This second statement sees events committed by the previous lock holder.
	var hasHistory bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM capability_channel_event)`).Scan(&hasHistory); err != nil || hasHistory {
		return err
	}
	result := evaluation{Category: "tool", Observed: len(ids), Recovered: len(ids)}
	releaseID, err := storeCapability(ctx, tx, key, runID, result)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO capability_release_evidence(release_id,trace_id)
		SELECT $1,id FROM unnest($2::text[]) AS refs(id)`, releaseID, ids); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE capability_channel SET release_id=$1 WHERE name='local'`, releaseID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO capability_channel_event(previous_release,next_release,action,source)
		VALUES (NULL,$1,'activate','automatic_daily')`, releaseID); err != nil {
		return err
	}
	return recordRunProgress(ctx, tx, runID, "automatic", "local_retry_release", "completed", 1)
}
