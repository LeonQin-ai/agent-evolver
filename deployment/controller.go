// Package deployment reconciles signed releases with a configured rollout service.
package deployment

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

const probeInterval = 15 * time.Second
const rolloutLockID = 937614386

var errBusy = errors.New("deployment channel is processing another operation")

type phase string

const (
	pending    phase = "pending"
	shadow     phase = "shadow"
	canary     phase = "canary"
	stable     phase = "stable"
	rolledBack phase = "rolled_back"
)

type rollout struct {
	ID         int64      `json:"id"`
	Candidate  string     `json:"candidate"`
	Baseline   string     `json:"baseline"`
	Phase      phase      `json:"phase"`
	Target     phase      `json:"target"`
	Version    int64      `json:"version"`
	Current    bool       `json:"current"`
	Gate       string     `json:"gate"`
	Misses     int        `json:"health_misses"`
	PhaseSince time.Time  `json:"phase_since"`
	CheckedAt  *time.Time `json:"checked_at"`
	NextProbe  time.Time  `json:"next_probe_at"`
}

const columns = "id, candidate, baseline, phase, target, version, current, gate, misses, phase_since, checked_at, next_probe_at"

func readRollout(row pgx.Row) (rollout, error) {
	var out rollout
	err := row.Scan(&out.ID, &out.Candidate, &out.Baseline, &out.Phase, &out.Target, &out.Version, &out.Current,
		&out.Gate, &out.Misses, &out.PhaseSince, &out.CheckedAt, &out.NextProbe)
	return out, err
}

// Controller persists each operation before requesting a deployment change.
type Controller struct {
	db       *pgxpool.Pool
	platform platformClient
	verify   func(context.Context, string) error
	operator [32]byte
	clock    func() time.Time
}

// New validates the config for a single platform-managed release channel.
func New(db *pgxpool.Pool, baseURL, platformToken, operatorToken string, verify func(context.Context, string) error) (*Controller, error) {
	if db == nil || verify == nil || len(operatorToken) < 32 {
		return nil, errors.New("deployment requires PostgreSQL, release verification and a release operator token")
	}
	if db.Config().MaxConns < 2 {
		return nil, errors.New("deployment requires a pool with at least two database connections")
	}
	platform, err := newPlatform(baseURL, platformToken)
	if err != nil {
		return nil, err
	}
	return &Controller{db, platform, verify, tokenHash("Bearer " + operatorToken), time.Now}, nil
}

// Init creates rollout state and its audit tables.
func (c *Controller) Init(ctx context.Context) error {
	return pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", rolloutLockID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol)
		return err
	})
}

func (c *Controller) transaction(ctx context.Context, apply func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		var acquired bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", rolloutLockID).Scan(&acquired); err != nil {
			return err
		}
		if !acquired {
			return errBusy
		}
		return apply(tx)
	})
}

func audit(ctx context.Context, tx pgx.Tx, id, version int64, action, reason string) error {
	_, err := tx.Exec(ctx, `INSERT INTO evolver_deployment_event(deployment_id,version,action,reason)
		VALUES($1,$2,$3,$4)`, id, version, action, reason)
	return err
}

// Run resumes pending transitions and probes the current deployment until ctx ends.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		opCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
		if err := c.step(opCtx); err != nil && !errors.Is(err, errBusy) && ctx.Err() == nil {
			log.Printf("deployment reconcile: %v", err)
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *Controller) step(ctx context.Context) error {
	return c.transaction(ctx, func(tx pgx.Tx) error {
		rec, err := readRollout(tx.QueryRow(ctx, "SELECT "+columns+" FROM evolver_deployment WHERE current AND phase <> 'rolled_back' AND next_probe_at <= $1", c.clock()))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if rec.Phase != rec.Target {
			return c.transition(ctx, tx, rec)
		}
		return c.probe(ctx, tx, rec)
	})
}

func (c *Controller) transition(ctx context.Context, tx pgx.Tx, rec rollout) error {
	verifyID := rec.Candidate
	if rec.Target == rolledBack {
		verifyID = rec.Baseline
	}
	reason := ""
	if err := c.verify(ctx, verifyID); err != nil {
		reason = "release verification failed"
	} else if err := c.platform.transition(ctx, rec); err != nil {
		reason = err.Error()
	}
	next := c.clock().Add(probeInterval)
	if reason != "" {
		if _, err := tx.Exec(ctx, "UPDATE evolver_deployment SET next_probe_at=$2 WHERE id=$1", rec.ID, next); err != nil {
			return err
		}
		return audit(ctx, tx, rec.ID, rec.Version, "transition_retry", reason)
	}
	_, err := tx.Exec(ctx, `UPDATE evolver_deployment SET phase=target,version=version+1,gate='waiting',misses=0,
		phase_since=$2,checked_at=NULL,next_probe_at=$3,updated_at=$2 WHERE id=$1`, rec.ID, c.clock(), next)
	if err != nil {
		return err
	}
	return audit(ctx, tx, rec.ID, rec.Version+1, "transition_applied", string(rec.Target))
}

func classify(h health, rec rollout, now time.Time) (string, string) {
	if h.Candidate != rec.Candidate || h.Phase != rec.Phase ||
		h.WindowStart.Before(rec.PhaseSince) || h.WindowStart.After(h.ObservedAt) ||
		h.ObservedAt.Before(now.Add(-time.Minute)) || h.ObservedAt.After(now.Add(5*time.Second)) ||
		h.Readiness == nil {
		return "unavailable", "missing or stale health evidence"
	}
	if !*h.Readiness {
		return "unhealthy", "runtime readiness failed"
	}
	if h.Samples == nil || h.ErrorBPS == nil || h.P95MS == nil || h.BaselineP95MS == nil {
		return "unavailable", "missing health metrics"
	}
	if *h.Samples < 0 || *h.ErrorBPS < 0 || *h.ErrorBPS > 10000 || *h.P95MS < 0 ||
		*h.P95MS > 3600000 || *h.BaselineP95MS < 0 || *h.BaselineP95MS > 3600000 {
		return "unavailable", "invalid health metrics"
	}
	if *h.Samples < 20 || *h.BaselineP95MS == 0 || *h.P95MS == 0 {
		return "waiting", "insufficient candidate or baseline measurements"
	}
	if *h.ErrorBPS > 100 || *h.P95MS*100 > *h.BaselineP95MS*125 {
		return "unhealthy", "error rate or latency exceeded the release gate"
	}
	return "healthy", ""
}

func (c *Controller) probe(ctx context.Context, tx pgx.Tx, rec rollout) error {
	reading, readErr := c.platform.health(ctx, rec)
	now := c.clock()
	gate, reason := classify(reading, rec, now)
	if readErr != nil {
		gate, reason = "unavailable", readErr.Error()
	}
	misses := 0
	if gate == "unavailable" {
		misses = rec.Misses + 1
	}
	target, version := rec.Target, rec.Version
	next := now.Add(probeInterval)
	lackEvidence := gate == "waiting" && rec.Phase != stable && now.Sub(rec.PhaseSince) >= 10*time.Minute
	if gate == "unhealthy" || misses >= 3 || lackEvidence {
		target, version = rolledBack, rec.Version+1
		next = now
		if err := audit(ctx, tx, rec.ID, version, "automatic_rollback", reason); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE evolver_deployment SET gate=$2,misses=$3,checked_at=$4,
		next_probe_at=$5,target=$6,version=$7,updated_at=$4 WHERE id=$1`,
		rec.ID, gate, misses, now, next, target, version)
	return err
}

// Register mounts authenticated operator APIs.
func (c *Controller) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/deployments", c.authorize(c.create))
	mux.HandleFunc("GET /v1/deployments/{id}", c.authorize(c.read))
	mux.HandleFunc("GET /v1/deployments/{id}/events", c.authorize(c.events))
	mux.HandleFunc("POST /v1/deployments/{id}/advance", c.authorize(c.change(false)))
	mux.HandleFunc("POST /v1/deployments/{id}/rollback", c.authorize(c.change(true)))
}

func (c *Controller) verifyRelease(ctx context.Context, id string) error {
	if err := c.verify(ctx, id); err != nil {
		return fmt.Errorf("%w: release %s", errUnverified, id)
	}
	return nil
}
