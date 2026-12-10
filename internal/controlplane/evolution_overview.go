package controlplane

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// Project the public fields explicitly. Task results contain private traces, and
// neither those results nor full trigger keys belong in the desktop overview.
const overviewQuery = `WITH daily AS (
	SELECT id, split_part(trigger_key, ':', 2) AS day, created_at, completed_at, cancelled_at, failed_at
	FROM evolution_run WHERE trigger_key LIKE 'daily:%' ORDER BY id DESC LIMIT 1
), last_change AS (
	SELECT ev.*, prior.min_failures AS old_minimum, next.min_failures AS new_minimum,
		next.report, split_part(run.trigger_key, ':', 1) AS trigger_kind
	FROM evolution_strategy_event ev
	JOIN evolution_strategy prior ON prior.revision=ev.from_revision
	JOIN evolution_strategy next ON next.revision=ev.to_revision
	LEFT JOIN evolution_run run ON ev.action='promote' AND run.id=ev.to_revision
	ORDER BY ev.generation DESC LIMIT 1
)
SELECT jsonb_build_object('revision', c.revision, 'generation', c.generation,
	'frozen', c.frozen, 'min_failures', s.min_failures),
	(SELECT jsonb_build_object('action', action, 'at', created_at,
		'from_min_failures', old_minimum, 'to_min_failures', new_minimum,
		'trigger', CASE WHEN action <> 'promote' THEN 'manual'
			WHEN trigger_kind IN ('daily', 'manual', 'event') THEN trigger_kind ELSE 'other' END,
		'audit_samples', CASE WHEN action='promote' THEN COALESCE(jsonb_array_length(report->'evidence'), 0) ELSE 0 END,
		'net_recovery_gain', CASE WHEN action='promote' THEN COALESCE(report->'net_recovery_gain', '0'::jsonb) ELSE '0'::jsonb END,
		'lost_recoveries', CASE WHEN action='promote' THEN COALESCE(report->'lost_recoveries', '0'::jsonb) ELSE '0'::jsonb END)
	FROM last_change),
	(SELECT jsonb_build_object('id', d.id, 'date', day, 'started_at', d.created_at,
		'finished_at', COALESCE(d.completed_at, d.cancelled_at, d.failed_at),
		'state', CASE WHEN d.completed_at IS NOT NULL THEN 'completed' WHEN d.cancelled_at IS NOT NULL THEN 'cancelled'
			WHEN d.failed_at IS NOT NULL THEN 'failed' ELSE 'pending' END,
		'stages_completed', stages.done, 'stages_total', stages.total,
		'outcome', CASE WHEN d.cancelled_at IS NOT NULL THEN 'cancelled' WHEN d.failed_at IS NOT NULL THEN 'failed'
			WHEN d.completed_at IS NULL THEN 'pending'
			WHEN shadow.result->>'action' IN ('promoted','rejected','frozen','insufficient_fresh_evidence','stale_baseline')
			THEN shadow.result->>'action' ELSE 'unchanged' END,
		'holdout', CASE WHEN jsonb_typeof(sel.result->'candidate')='object' THEN jsonb_build_object(
			'category', CASE WHEN sel.result->'candidate'->>'category' IN ('tool','timeout','execution','cancelled','success')
				THEN sel.result->'candidate'->>'category' ELSE 'other' END,
			'observed', sel.result->'candidate'->'observed', 'recovered', sel.result->'candidate'->'recovered') END)
	FROM daily d
	CROSS JOIN LATERAL (SELECT count(*) AS total, count(*) FILTER (WHERE state='completed') AS done
		FROM evolution_task WHERE run_id=d.id) stages
	LEFT JOIN evolution_task shadow ON shadow.run_id=d.id AND shadow.name='strategy_shadow'
	LEFT JOIN evolution_task sel ON sel.run_id=d.id AND sel.name='select'),
	(SELECT release_id FROM capability_channel WHERE name='local'),
	(SELECT COALESCE(jsonb_agg(profile ORDER BY changed DESC NULLS LAST, activity DESC, name), '[]'::jsonb)
	 FROM (SELECT state.name, event.created_at AS changed, GREATEST(profile.created_at, event.created_at, review.created_at) AS activity,
		jsonb_build_object('name', state.name, 'active', state.active_release IS NOT NULL,
			'generation', state.generation, 'frozen', state.frozen,
			'event', CASE WHEN event.action IS NOT NULL THEN
				jsonb_build_object('action', event.action, 'at', event.created_at) END,
			'review', CASE WHEN review.run_id IS NOT NULL THEN
				jsonb_build_object('run_id', review.run_id, 'action', review.action, 'at', review.created_at,
					'training_count', review.training_count, 'holdout_count', review.holdout_count,
					'baseline_matches', review.baseline_matches, 'challenger_matches', review.challenger_matches) END) AS profile
		FROM learned_workflow_state state JOIN learned_workflow_profile profile ON profile.name=state.name
		LEFT JOIN LATERAL (SELECT action, created_at FROM learned_workflow_event WHERE name=state.name
			ORDER BY generation DESC LIMIT 1) event ON true
		LEFT JOIN LATERAL (SELECT run_id, action, created_at, training_count, holdout_count, baseline_matches, challenger_matches
			FROM learned_workflow_review WHERE name=state.name ORDER BY run_id DESC LIMIT 1) review ON true
		ORDER BY changed DESC NULLS LAST, activity DESC, state.name LIMIT 6) latest)
FROM evolution_strategy_channel c JOIN evolution_strategy s ON s.revision=c.revision WHERE c.name='discovery'`

type evolutionOverview struct {
	Schema       int             `json:"schema"`
	Strategy     json.RawMessage `json:"strategy"`
	LastChange   json.RawMessage `json:"last_change"`
	LatestDaily  json.RawMessage `json:"latest_daily"`
	Learned      json.RawMessage `json:"learned_workflows"`
	RuntimeRetry struct {
		Active  bool                 `json:"active"`
		Rollout *runtimeRetryRollout `json:"rollout"`
	} `json:"runtime_retry"`
}

type runtimeRetryRollout struct {
	Source    string    `json:"source"`
	At        time.Time `json:"at"`
	RunID     int64     `json:"run_id"`
	Observed  int       `json:"observed"`
	Recovered int       `json:"recovered"`
}

func (e engine) evolutionOverview(key ed25519.PrivateKey) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx := req.Context()
		tx, err := e.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			dbError(w, err)
			return
		}
		defer tx.Rollback(ctx)
		out := evolutionOverview{Schema: 1}
		var releaseID *string
		if err := tx.QueryRow(ctx, overviewQuery).Scan(&out.Strategy, &out.LastChange, &out.LatestDaily, &releaseID, &out.Learned); err != nil {
			dbError(w, err)
			return
		}
		if key != nil && releaseID != nil {
			registry := releaseRegistry{e, key}
			manifest, err := registry.loadCapability(ctx, tx, *releaseID)
			if err != nil {
				dbError(w, err)
				return
			}
			out.RuntimeRetry.Active = manifest.allowsBoundedRetry("tool")
			if out.RuntimeRetry.Active {
				rollout := &runtimeRetryRollout{Observed: manifest.Evaluation.Observed, Recovered: manifest.Evaluation.Recovered}
				err = tx.QueryRow(ctx, `SELECT ev.source, ev.created_at, r.run_id
					FROM capability_channel_event ev JOIN capability_release r ON r.id=ev.next_release
					WHERE ev.action='activate' AND ev.next_release=$1 ORDER BY ev.id DESC LIMIT 1`, *releaseID).
					Scan(&rollout.Source, &rollout.At, &rollout.RunID)
				if err == nil {
					out.RuntimeRetry.Rollout = rollout
				} else if !errors.Is(err, pgx.ErrNoRows) {
					dbError(w, err)
					return
				}
			}
		}
		if err := tx.Commit(ctx); err != nil {
			dbError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}
