package controlplane

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	textworkflow "agent-evolver/internal/workflow"

	"github.com/jackc/pgx/v5"
)

type learnedWorkflowRegistry struct {
	engine
	key ed25519.PrivateKey
}

type learnedManifest struct {
	Schema     int                 `json:"schema"`
	Name       string              `json:"name"`
	RunID      int64               `json:"run_id"`
	Prior      *string             `json:"prior_release"`
	Workflow   []textworkflow.Step `json:"workflow"`
	Tool       toolDefinition      `json:"tool"`
	Skill      string              `json:"skill_markdown"`
	Prompt     string              `json:"prompt"`
	Training   int                 `json:"training_samples"`
	Holdout    int                 `json:"holdout_samples"`
	Baseline   int                 `json:"baseline_matches"`
	Challenger int                 `json:"challenger_matches"`
	Evidence   []int64             `json:"holdout_evidence_sequences"`
}

type learnedState struct {
	Active     *string `json:"active_release"`
	Generation int64   `json:"generation"`
	Frozen     bool    `json:"frozen"`
	Cursor     int64   `json:"-"`
}

func workflowTokens(key ed25519.PrivateKey, operator, training, holdout string, separate ...string) error {
	if len(key) != ed25519.PrivateKeySize || len(operator) < 32 || len(training) < 32 || len(holdout) < 32 ||
		training == holdout {
		return errors.New("workflow learning requires release signing and distinct training and holdout tokens of at least 32 bytes")
	}
	for _, token := range append([]string{operator}, separate...) {
		if token == training || token == holdout {
			return errors.New("workflow evidence tokens must be separate from all other credentials")
		}
	}
	return nil
}

func (r learnedWorkflowRegistry) register(mux *http.ServeMux, operator, training, holdout string) {
	mux.HandleFunc("GET /v1/workflows", r.list)
	mux.HandleFunc("GET /v1/workflows/{name}", r.active)
	mux.HandleFunc("GET /v1/workflows/{name}/versions/{id}", r.version)
	mux.HandleFunc("POST /v1/workflows/execute", r.execute)
	mux.HandleFunc("PUT /v1/workflows/{name}", authorizedOperator(operator, r.configure))
	mux.HandleFunc("GET /v1/workflows/{name}/reviews", authorizedOperator(operator, r.reviews))
	mux.HandleFunc("POST /v1/workflows/{name}/rollback", authorizedOperator(operator, r.change("rollback")))
	mux.HandleFunc("POST /v1/workflows/{name}/resume", authorizedOperator(operator, r.change("resume")))
	mux.HandleFunc("POST /v1/evidence/workflows/{name}/training", authorizedOperator(training, r.submit("training")))
	mux.HandleFunc("POST /v1/evidence/workflows/{name}/holdout", authorizedOperator(holdout, r.submit("holdout")))
}

func workflowName(w http.ResponseWriter, req *http.Request) (string, bool) {
	name := req.PathValue("name")
	if !textworkflow.ValidName(name) {
		http.Error(w, "invalid workflow name", http.StatusBadRequest)
		return "", false
	}
	return name, true
}

var errWorkflowConflict = errors.New("workflow state or evidence conflicts")

func workflowError(w http.ResponseWriter, req *http.Request, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		http.NotFound(w, req)
	case errors.Is(err, errWorkflowConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		dbError(w, err)
	}
}

func (r learnedWorkflowRegistry) configure(w http.ResponseWriter, req *http.Request) {
	name, ok := workflowName(w, req)
	if !ok {
		return
	}
	var input struct {
		Confirm bool `json:"confirm"`
	}
	if !decode(w, req, &input) {
		return
	}
	if !input.Confirm {
		http.Error(w, "confirm must be true", http.StatusBadRequest)
		return
	}
	ctx := req.Context()
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(769212074)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO learned_workflow_profile(name) SELECT $1
			WHERE (SELECT count(*) FROM learned_workflow_profile)<32 ON CONFLICT DO NOTHING`, name)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO learned_workflow_state(name) SELECT name FROM learned_workflow_profile
			WHERE name=$1 ON CONFLICT DO NOTHING`, name)
		return err
	})
	if err == nil {
		var state learnedState
		state, err = loadLearnedState(ctx, r.db, name, false)
		if err == nil {
			writeJSON(w, http.StatusOK, state)
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			err = errWorkflowConflict
		}
	}
	workflowError(w, req, err)
}

type workflowRowReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadLearnedState(ctx context.Context, q workflowRowReader, name string, lock bool) (learnedState, error) {
	var state learnedState
	query := `SELECT active_release,generation,frozen,holdout_cursor FROM learned_workflow_state WHERE name=$1`
	if lock {
		query += ` FOR NO KEY UPDATE`
	}
	err := q.QueryRow(ctx, query, name).Scan(&state.Active, &state.Generation, &state.Frozen, &state.Cursor)
	return state, err
}

func (r learnedWorkflowRegistry) submit(split string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		name, ok := workflowName(w, req)
		if !ok {
			return
		}
		var input struct {
			ID       string  `json:"id"`
			Input    *string `json:"input"`
			Expected *string `json:"expected"`
		}
		if !decode(w, req, &input) {
			return
		}
		if !identifier.MatchString(input.ID) || input.Input == nil || input.Expected == nil ||
			!textworkflow.ValidText(*input.Input) || !textworkflow.ValidText(*input.Expected) {
			http.Error(w, "invalid workflow example", http.StatusBadRequest)
			return
		}
		ctx := req.Context()
		status := http.StatusCreated
		err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
			if _, err := loadLearnedState(ctx, tx, name, true); err != nil {
				return err
			}
			inserted, err := tx.Exec(ctx, `INSERT INTO learned_workflow_example(name,example_id,split,input_sha256,input,expected)
				SELECT $1,$2,$3,$4,$5,$6 WHERE (SELECT count(*) FROM learned_workflow_example WHERE name=$1)<8192
				ON CONFLICT DO NOTHING`, name, input.ID, split, releaseHash([]byte(*input.Input)), *input.Input, *input.Expected)
			if err != nil || inserted.RowsAffected() == 1 {
				return err
			}
			var same bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM learned_workflow_example WHERE name=$1
				AND example_id=$2 AND split=$3 AND input=$4 AND expected=$5)`,
				name, input.ID, split, *input.Input, *input.Expected).Scan(&same); err != nil {
				return err
			}
			if !same {
				return errWorkflowConflict
			}
			status = http.StatusOK
			return nil
		})
		if err != nil {
			workflowError(w, req, err)
			return
		}
		writeJSON(w, status, map[string]string{"id": input.ID})
	}
}

func (r learnedWorkflowRegistry) load(ctx context.Context, q workflowRowReader, name, id string) (signedRelease, learnedManifest, error) {
	release := signedRelease{ID: id, PublicKey: r.key.Public().(ed25519.PublicKey)}
	var manifest learnedManifest
	if err := q.QueryRow(ctx, `SELECT manifest,signature FROM learned_workflow_release WHERE name=$1 AND id=$2`,
		name, id).Scan((*[]byte)(&release.Manifest), &release.Signature); err != nil {
		return release, manifest, err
	}
	if releaseHash(release.Manifest) != id || !ed25519.Verify(release.PublicKey, release.Manifest, release.Signature) {
		return release, manifest, errors.New("learned workflow signature or content hash invalid")
	}
	if err := json.Unmarshal(release.Manifest, &manifest); err != nil {
		return release, manifest, err
	}
	if manifest.Schema != 1 || manifest.Name != name || len(manifest.Workflow) < 1 || len(manifest.Workflow) > 2 {
		return release, manifest, errors.New("invalid signed workflow manifest")
	}
	return release, manifest, nil
}

func (r learnedWorkflowRegistry) list(w http.ResponseWriter, req *http.Request) {
	var data []byte
	err := r.db.QueryRow(req.Context(), `SELECT COALESCE(jsonb_agg(jsonb_build_object('name',name,'active_release',active_release,
		'generation',generation,'frozen',frozen) ORDER BY name),'[]'::jsonb) FROM learned_workflow_state`).Scan(&data)
	if err != nil {
		dbError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}

func (r learnedWorkflowRegistry) active(w http.ResponseWriter, req *http.Request) {
	name, ok := workflowName(w, req)
	if !ok {
		return
	}
	state, err := loadLearnedState(req.Context(), r.db, name, false)
	if err != nil {
		workflowError(w, req, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, state)
}

func (r learnedWorkflowRegistry) version(w http.ResponseWriter, req *http.Request) {
	name, ok := workflowName(w, req)
	if !ok {
		return
	}
	id := req.PathValue("id")
	if len(id) != 64 || !identifier.MatchString(id) {
		http.NotFound(w, req)
		return
	}
	release, _, err := r.load(req.Context(), r.db, name, id)
	if err != nil {
		workflowError(w, req, err)
		return
	}
	writeJSON(w, http.StatusOK, release)
}

func (r learnedWorkflowRegistry) execute(w http.ResponseWriter, req *http.Request) {
	var input struct {
		Name  string  `json:"name"`
		Input *string `json:"input"`
	}
	if !decode(w, req, &input) {
		return
	}
	if !textworkflow.ValidName(input.Name) || input.Input == nil || !textworkflow.ValidText(*input.Input) {
		http.Error(w, textworkflow.ErrInput.Error(), http.StatusBadRequest)
		return
	}
	ctx := req.Context()
	state, err := loadLearnedState(ctx, r.db, input.Name, false)
	if err == nil && state.Active == nil {
		err = pgx.ErrNoRows
	}
	if err != nil {
		workflowError(w, req, err)
		return
	}
	_, manifest, err := r.load(ctx, r.db, input.Name, *state.Active)
	if err != nil {
		workflowError(w, req, err)
		return
	}
	output, err := textworkflow.Apply(manifest.Workflow, *input.Input)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"output": output, "release_id": *state.Active})
}

func (r learnedWorkflowRegistry) reviews(w http.ResponseWriter, req *http.Request) {
	name, ok := workflowName(w, req)
	if !ok {
		return
	}
	var data []byte
	err := r.db.QueryRow(req.Context(), `SELECT jsonb_build_object('reviews',COALESCE((SELECT jsonb_agg(to_jsonb(x) ORDER BY x.run_id DESC)
		FROM (SELECT * FROM learned_workflow_review WHERE name=$1 ORDER BY run_id DESC LIMIT 100) x),'[]'::jsonb),
		'events',COALESCE((SELECT jsonb_agg(to_jsonb(x) ORDER BY x.generation DESC)
		FROM (SELECT * FROM learned_workflow_event WHERE name=$1 ORDER BY generation DESC LIMIT 100) x),'[]'::jsonb))
		FROM learned_workflow_profile WHERE name=$1`, name).Scan(&data)
	if err != nil {
		workflowError(w, req, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, json.RawMessage(data))
}

func (r learnedWorkflowRegistry) change(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		name, ok := workflowName(w, req)
		if !ok {
			return
		}
		var input struct {
			Generation *int64 `json:"expected_generation"`
		}
		if !decode(w, req, &input) {
			return
		}
		if input.Generation == nil || *input.Generation < 0 {
			http.Error(w, "expected_generation is required", http.StatusBadRequest)
			return
		}
		ctx := req.Context()
		var state learnedState
		err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
			current, err := loadLearnedState(ctx, tx, name, true)
			if err != nil {
				return err
			}
			if current.Generation != *input.Generation {
				return errWorkflowConflict
			}
			state = current
			if action == "rollback" {
				if current.Active == nil {
					return errWorkflowConflict
				}
				_, manifest, err := r.load(ctx, tx, name, *current.Active)
				if err != nil {
					return err
				}
				if manifest.Prior != nil {
					if _, _, err := r.load(ctx, tx, name, *manifest.Prior); err != nil {
						return err
					}
				}
				state.Active, state.Frozen = manifest.Prior, true
			} else if !current.Frozen {
				return errWorkflowConflict
			} else {
				state.Frozen = false
			}
			state.Generation++
			return changeLearnedState(ctx, tx, name, action, current, state)
		})
		if err != nil {
			workflowError(w, req, err)
			return
		}
		writeJSON(w, http.StatusOK, state)
	}
}

func changeLearnedState(ctx context.Context, tx pgx.Tx, name, action string, old, next learnedState) error {
	if _, err := tx.Exec(ctx, `UPDATE learned_workflow_state SET active_release=$2,generation=$3,frozen=$4 WHERE name=$1`,
		name, next.Active, next.Generation, next.Frozen); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO learned_workflow_event(name,generation,from_release,to_release,action) VALUES($1,$2,$3,$4,$5)`,
		name, next.Generation, old.Active, next.Active, action)
	return err
}

func (r learnedWorkflowRegistry) work(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		call, stop := context.WithTimeout(ctx, 5*time.Second)
		worked, err := r.reviewNext(call)
		stop()
		if err != nil && ctx.Err() == nil {
			log.Printf("learned workflow review: %v", err)
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (r learnedWorkflowRegistry) reviewNext(ctx context.Context) (bool, error) {
	worked := false
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var name string
		var id int64
		var cutoff, deadline time.Time
		var state learnedState
		err := tx.QueryRow(ctx, `SELECT s.name,r.id,r.created_at,r.budget_deadline,s.active_release,s.generation,s.frozen,s.holdout_cursor
			FROM learned_workflow_state s JOIN learned_workflow_profile p ON p.name=s.name CROSS JOIN LATERAL
			(SELECT id,created_at,budget_deadline FROM evolution_run WHERE trigger_key LIKE 'daily:%' AND completed_at IS NOT NULL
				AND budget_deadline>clock_timestamp()
				AND created_at>=p.created_at AND created_at>=now()-interval '48 hours'
				AND NOT EXISTS (SELECT 1 FROM learned_workflow_review WHERE name=s.name AND run_id=evolution_run.id)
				ORDER BY id LIMIT 1) r ORDER BY r.id,s.name FOR NO KEY UPDATE OF s SKIP LOCKED LIMIT 1`).
			Scan(&name, &id, &cutoff, &deadline, &state.Active, &state.Generation, &state.Frozen, &state.Cursor)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		worked = true
		reviewCtx, stop := context.WithDeadline(ctx, deadline)
		defer stop()
		if err := r.review(reviewCtx, tx, name, id, cutoff, state); err != nil {
			return err
		}
		return reviewCtx.Err()
	})
	return worked, err
}

func loadWorkflowExamples(ctx context.Context, tx pgx.Tx, name, split string, cutoff time.Time, cursor int64) ([]textworkflow.Example, error) {
	rows, err := tx.Query(ctx, `SELECT sequence,input,expected FROM learned_workflow_example
		WHERE name=$1 AND split=$2 AND received_at<=$3 AND sequence>$4
		ORDER BY CASE WHEN split='training' THEN -sequence ELSE sequence END LIMIT $5`, name, split, cutoff, cursor, textworkflow.MaxExamples)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[textworkflow.Example])
}

func (r learnedWorkflowRegistry) review(ctx context.Context, tx pgx.Tx, name string, runID int64, cutoff time.Time, state learnedState) error {
	training, err := loadWorkflowExamples(ctx, tx, name, "training", cutoff, 0)
	if err != nil {
		return err
	}
	holdout, err := loadWorkflowExamples(ctx, tx, name, "holdout", cutoff, state.Cursor)
	if err != nil {
		return err
	}
	action, baseline, challenger := "awaiting_examples", 0, 0
	if state.Frozen {
		action = "frozen"
	} else if len(holdout) >= textworkflow.MinExamples && (len(training) >= textworkflow.MinExamples || state.Active != nil) {
		action, baseline, challenger, err = r.compare(ctx, tx, name, runID, state, training, holdout)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE learned_workflow_state SET holdout_cursor=$2 WHERE name=$1`,
			name, holdout[len(holdout)-1].Sequence); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO learned_workflow_review(name,run_id,training_count,holdout_count,baseline_matches,challenger_matches,action)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, name, runID, len(training), len(holdout), baseline, challenger, action)
	if err != nil {
		return err
	}
	switch action {
	case "promoted":
		return recordRunProgress(ctx, tx, runID, "automatic", "workflow_release", "completed", 1)
	case "automatic_rollback":
		return recordRunProgress(ctx, tx, runID, "automatic", "workflow_rollback", "completed", 1)
	default:
		return nil
	}
}

func (r learnedWorkflowRegistry) compare(ctx context.Context, tx pgx.Tx, name string, runID int64,
	state learnedState, training, holdout []textworkflow.Example) (string, int, int, error) {
	var current learnedManifest
	if state.Active != nil {
		var err error
		_, current, err = r.load(ctx, tx, name, *state.Active)
		if err != nil {
			return "", 0, 0, err
		}
	}
	baseline := textworkflow.Score(current.Workflow, holdout)
	steps := textworkflow.Fit(training)
	challenger := 0
	if steps != nil {
		challenger = textworkflow.Score(steps, holdout)
	}
	next := state
	next.Generation++
	if challenger == len(holdout) && challenger > baseline {
		sequences := make([]int64, len(holdout))
		for i, sample := range holdout {
			sequences[i] = sample.Sequence
		}
		manifest := learnedManifest{
			Schema: 1, Name: name, RunID: runID, Prior: state.Active, Workflow: steps,
			Tool:     toolDefinition{"evolved_workflow", "read_only", []string{"name", "input"}, "output"},
			Skill:    fmt.Sprintf("# %s\n\nInput: UTF-8 text, at most 1024 bytes.\nOutput: transformed text.\nScope: local data transformation.\nPermission: read only.\nIndependent replay: %d / %d.", name, challenger, len(holdout)),
			Prompt:   fmt.Sprintf("Use evolved_workflow with name %s for the explicitly requested transformation. Pass only the text supplied for this task.", name),
			Training: len(training), Holdout: len(holdout), Baseline: baseline, Challenger: challenger, Evidence: sequences,
		}
		data, err := json.Marshal(manifest)
		if err != nil {
			return "", baseline, challenger, err
		}
		id := releaseHash(data)
		if _, err := tx.Exec(ctx, `INSERT INTO learned_workflow_release(id,name,run_id,prior_release,manifest,signature)
			VALUES($1,$2,$3,$4,$5,$6)`, id, name, runID, state.Active, data, ed25519.Sign(r.key, data)); err != nil {
			return "", baseline, challenger, err
		}
		next.Active = &id
		return "promoted", baseline, challenger, changeLearnedState(ctx, tx, name, "promoted", state, next)
	}
	if state.Active != nil && baseline*2 <= len(holdout) {
		next.Active, next.Frozen = nil, true
		if current.Prior != nil {
			_, prior, err := r.load(ctx, tx, name, *current.Prior)
			if err != nil {
				return "", baseline, challenger, err
			}
			if textworkflow.Score(prior.Workflow, holdout) == len(holdout) {
				next.Active = current.Prior
			}
		}
		return "automatic_rollback", baseline, challenger, changeLearnedState(ctx, tx, name, "automatic_rollback", state, next)
	}
	if steps != nil && challenger < len(holdout) {
		return "rejected", baseline, challenger, nil
	}
	return "unchanged", baseline, challenger, nil
}
