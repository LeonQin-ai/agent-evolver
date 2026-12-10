package controlplane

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

type measuredPair struct {
	ID         string
	Recovered  bool
	ReceivedAt time.Time
}

// The worker and operator take the same channel lock. The release and
// health review share the transaction that completes this daily run.
func reconcileLocalRetry(ctx context.Context, tx pgx.Tx, runID int64, key ed25519.PrivateKey) error {
	var current *string
	if err := tx.QueryRow(ctx, `SELECT release_id FROM capability_channel WHERE name='local' FOR UPDATE`).Scan(&current); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT t.id, t.retry_succeeded, t.received_at
		FROM evolution_task c CROSS JOIN LATERAL jsonb_to_recordset(
			CASE WHEN jsonb_typeof(c.result)='array' THEN c.result ELSE '[]'::jsonb END) AS p(
			id text, category text, operation text, succeeded boolean, retry_succeeded boolean, trusted_evidence boolean)
		JOIN evolution_trace t ON t.id=p.id AND t.retry_succeeded=p.retry_succeeded
		WHERE c.run_id=$1 AND c.name='collect' AND c.state='completed'
		AND p.operation=$2 AND t.operation=$2 AND p.category='tool' AND t.category='tool'
		AND NOT p.succeeded AND NOT t.succeeded AND p.trusted_evidence AND t.trusted_evidence
		AND NOT EXISTS (SELECT 1 FROM capability_health_evidence used WHERE used.trace_id=t.id)
		ORDER BY t.id`, runID, fileReadRetryOperation)
	if err != nil {
		return err
	}
	pairs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[measuredPair])
	if err != nil {
		return err
	}
	if current != nil {
		return reviewLocalRetry(ctx, tx, runID, *current, pairs)
	}
	return activateLocalRetry(ctx, tx, runID, key, pairs)
}

func activateLocalRetry(ctx context.Context, tx pgx.Tx, runID int64, key ed25519.PrivateKey, pairs []measuredPair) error {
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
	// A manual activation or rollback takes precedence over bootstrap.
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
	if _, err := tx.Exec(ctx, `INSERT INTO capability_channel_event(previous_release,next_release,action,source,created_at)
		VALUES (NULL,$1,'activate','automatic_daily',clock_timestamp())`, releaseID); err != nil {
		return err
	}
	return recordRunProgress(ctx, tx, runID, "automatic", "local_retry_release", "completed", 1)
}

func reviewLocalRetry(ctx context.Context, tx pgx.Tx, runID int64, current string, pairs []measuredPair) error {
	var source string
	var activated time.Time
	err := tx.QueryRow(ctx, `SELECT source,created_at FROM capability_channel_event
		WHERE action='activate' AND next_release=$1 ORDER BY id DESC LIMIT 1`, current).Scan(&source, &activated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || source != "automatic_daily" {
		return err
	}
	ids, recovered := make([]string, 0, len(pairs)), 0
	for _, pair := range pairs {
		if !pair.ReceivedAt.After(activated) || !holdout(pair.ID) {
			continue
		}
		ids = append(ids, pair.ID)
		if pair.Recovered {
			recovered++
		}
	}
	if len(ids) < minimumLocalRetryHoldout {
		return nil
	}
	action := "retain"
	if recovered*2 <= len(ids) {
		action = "rollback"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO capability_health_review(run_id,release_id,observed,recovered,action)
		VALUES ($1,$2,$3,$4,$5)`, runID, current, len(ids), recovered, action); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO capability_health_evidence(run_id,trace_id)
		SELECT $1,id FROM unnest($2::text[]) AS refs(id)`, runID, ids); err != nil {
		return err
	}
	if action == "retain" {
		return recordRunProgress(ctx, tx, runID, "automatic", "local_retry_review", "completed", 1)
	}
	if _, err := tx.Exec(ctx, `UPDATE capability_channel SET release_id=NULL WHERE name='local'`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO capability_channel_event(previous_release,next_release,action,source,reason)
		VALUES ($1,NULL,'rollback','automatic_daily','holdout_recovery_regressed')`, current); err != nil {
		return err
	}
	return recordRunProgress(ctx, tx, runID, "automatic", "local_retry_rollback", "completed", 1)
}
