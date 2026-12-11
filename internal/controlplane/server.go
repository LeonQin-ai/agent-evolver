package controlplane

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"agent-evolver/deployment"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var identifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,95}$")

func controlListen(configured string) (string, error) {
	if configured == "" {
		return "127.0.0.1:8085", nil
	}
	host, port, err := net.SplitHostPort(configured)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || number < 1 || number > 65535 || !net.ParseIP(host).IsLoopback() {
		return "", errors.New("EVOLVER_LISTEN must be a loopback IP address with a valid port")
	}
	return net.JoinHostPort(host, strconv.Itoa(number)), nil
}

// Run starts the control plane or executes the requested CLI subcommand.
func Run(args []string, stdout io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(args) != 0 {
		switch args[0] {
		case "format-patch":
			return runCodeCommand(ctx, args[1:], stdout)
		case "research-plan":
			return runResearchCommand(ctx, args[1:], stdout)
		case "experiment":
			return runExperimentCommand(ctx, args[1:], stdout)
		case "approve-experiment":
			return runEvaluatorApprovalCommand(ctx, args[1:], stdout)
		case "publish-experiment":
			return runPublishCommand(ctx, args[1:], stdout)
		}
		return fmt.Errorf("unknown command %q", args[0])
	}
	if _, err := readRunBudget(); err != nil {
		return err
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	listen, err := controlListen(os.Getenv("EVOLVER_LISTEN"))
	if err != nil {
		return err
	}
	zone := os.Getenv("EVOLUTION_TZ")
	if zone == "" {
		zone = "Asia/Shanghai"
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return err
	}
	daily := os.Getenv("EVOLUTION_DAILY_AT")
	if daily == "" {
		daily = "03:00"
	}
	at, err := time.Parse("15:04", daily)
	if err != nil {
		return err
	}
	primary, err := newLightAgent(os.Getenv("LIGHT_AGENT_URL"), os.Getenv("LIGHT_AGENT_SOURCE"), os.Getenv("LIGHT_AGENT_TOKEN"))
	if err != nil {
		return err
	}
	sources, err := lightAgentSources(primary, os.Getenv("LIGHT_AGENT_SOURCES_FILE"))
	if err != nil {
		return err
	}
	lessonBase := os.Getenv("LIGHT_AGENT_LESSON_URL")
	if lessonBase == "" {
		lessonBase = os.Getenv("LIGHT_AGENT_URL")
	}
	lessonToken := os.Getenv("LIGHT_AGENT_LESSON_TOKEN")
	if lessonToken != "" && lessonToken == os.Getenv("LIGHT_AGENT_TOKEN") {
		return errors.New("LIGHT_AGENT_LESSON_TOKEN must be separate from LIGHT_AGENT_TOKEN")
	}
	memoryPublisher, err := newLessonSync(lessonBase, lessonToken)
	if err != nil {
		return err
	}
	key, err := releaseKey(os.Getenv("EVOLVER_RELEASE_SEED"))
	if err != nil {
		return err
	}
	operatorToken := os.Getenv("EVOLVER_RELEASE_TOKEN")
	if (key != nil || operatorToken != "") && len(operatorToken) < 32 {
		return errors.New("EVOLVER_RELEASE_TOKEN must contain at least 32 bytes when configured")
	}
	evidenceToken := os.Getenv("EVOLVER_EVIDENCE_TOKEN")
	if evidenceToken != "" && (len(evidenceToken) < 32 || evidenceToken == operatorToken) {
		return errors.New("EVOLVER_EVIDENCE_TOKEN must be a separate token of at least 32 bytes")
	}
	localRetry, err := automaticLocalRetryKey(os.Getenv("EVOLVER_AUTO_LOCAL_RETRY"), key, operatorToken, evidenceToken)
	if err != nil {
		return err
	}
	dagWorkers := 2
	if setting := os.Getenv("EVOLUTION_DAG_WORKERS"); setting != "" {
		dagWorkers, err = strconv.Atoi(setting)
		if err != nil || dagWorkers < 1 || dagWorkers > 8 {
			return errors.New("EVOLUTION_DAG_WORKERS must be an integer between 1 and 8")
		}
	}
	var sourceGrace time.Duration
	if value := os.Getenv("EVOLVER_SOURCE_STARTUP_GRACE"); value != "" {
		sourceGrace, err = time.ParseDuration(value)
		if err != nil || sourceGrace < 0 || sourceGrace > time.Minute {
			return errors.New("EVOLVER_SOURCE_STARTUP_GRACE must be a duration between 0 and 1m")
		}
	}
	boot, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	db, err := pgxpool.New(boot, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	err = pgx.BeginFunc(boot, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(boot, "SELECT pg_advisory_xact_lock(769212068)"); err != nil {
			return err
		}
		_, err := tx.Exec(boot, schema, pgx.QueryExecModeSimpleProtocol)
		return err
	})
	if err != nil {
		return fmt.Errorf("initialize database: %w", err)
	}

	e := engine{db}
	archive, err := newDailyArchive(e, os.Getenv("EVOLVER_DAILY_RECORD_DIR"))
	if err != nil {
		return err
	}
	var workers sync.WaitGroup
	var extensions []func(*http.ServeMux)
	if evidenceToken != "" {
		extensions = append(extensions, func(mux *http.ServeMux) {
			mux.HandleFunc("POST /v1/evidence/traces", authorizedOperator(evidenceToken, e.ingestTrusted))
		})
	}
	workflowTraining, workflowHoldout := os.Getenv("EVOLVER_WORKFLOW_TRAINING_TOKEN"), os.Getenv("EVOLVER_WORKFLOW_HOLDOUT_TOKEN")
	if workflowTraining != "" || workflowHoldout != "" {
		if err := workflowTokens(key, operatorToken, workflowTraining, workflowHoldout, evidenceToken, lessonToken,
			os.Getenv("LIGHT_AGENT_TOKEN"), os.Getenv("EVOLVER_PLATFORM_TOKEN"), os.Getenv("EVOLVER_RESEARCH_TOKEN")); err != nil {
			return err
		}
		registry := learnedWorkflowRegistry{e, key}
		extensions = append(extensions, func(mux *http.ServeMux) { registry.register(mux, operatorToken, workflowTraining, workflowHoldout) })
		workers.Add(1)
		go func() {
			defer workers.Done()
			registry.work(ctx)
		}()
	}
	sourceReleases, err := newSourceRegistry(false)
	if err != nil {
		return err
	}
	platformToken := os.Getenv("EVOLVER_PLATFORM_TOKEN")
	sourceReadToken := os.Getenv("EVOLVER_SOURCE_REGISTRY_READ_TOKEN")
	if sourceReadToken != "" {
		if sourceReleases == nil || len(sourceReadToken) < 32 || sourceReadToken == operatorToken ||
			sourceReadToken == platformToken || sourceReadToken == evidenceToken ||
			sourceReadToken == workflowTraining || sourceReadToken == workflowHoldout || sourceReadToken == lessonToken ||
			sourceReadToken == os.Getenv("LIGHT_AGENT_TOKEN") || sourceReadToken == os.Getenv("EVOLVER_RESEARCH_TOKEN") {
			return errors.New("EVOLVER_SOURCE_REGISTRY_READ_TOKEN requires a source registry and a separate token of at least 32 bytes")
		}
	}
	if sourceReleases != nil {
		extensions = append(extensions, func(mux *http.ServeMux) { sourceReleases.register(mux, operatorToken, platformToken, sourceReadToken) })
	}
	automatic, err := newAutomaticResearch(e, os.Getenv("EVOLVER_AUTOMATIC_RESEARCH"))
	if err != nil {
		return err
	}
	if automatic != nil && len(operatorToken) < 32 {
		return errors.New("automatic research requires an operator token for its audit endpoint")
	}
	platformURL := os.Getenv("EVOLVER_PLATFORM_URL")
	var promotion []deployment.AutomaticPromotion
	if shadow, canary := os.Getenv("EVOLVER_AUTO_SHADOW_DWELL"), os.Getenv("EVOLVER_AUTO_CANARY_DWELL"); shadow != "" || canary != "" {
		shadowDwell, shadowErr := time.ParseDuration(shadow)
		canaryDwell, canaryErr := time.ParseDuration(canary)
		if shadowErr != nil || canaryErr != nil || platformURL == "" {
			return errors.New("automatic rollout requires a platform URL and both EVOLVER_AUTO_SHADOW_DWELL and EVOLVER_AUTO_CANARY_DWELL durations")
		}
		promotion = append(promotion, deployment.AutomaticPromotion{ShadowDwell: shadowDwell, CanaryDwell: canaryDwell})
	}
	if platformURL != "" {
		if key == nil {
			return errors.New("platform deployment requires a release signing key")
		}
		registry := releaseRegistry{e, key}
		verify := func(ctx context.Context, id string) error { _, err := registry.load(ctx, db, id); return err }
		if sourceReleases != nil {
			verify = sourceReleases.verify
		}
		controller, err := deployment.New(db, platformURL, platformToken, operatorToken, verify, promotion...)
		if err != nil {
			return err
		}
		if err := controller.Init(boot); err != nil {
			return err
		}
		extensions = append(extensions, controller.Register)
		workers.Add(1)
		go func() {
			defer workers.Done()
			controller.Run(ctx)
		}()
	}
	if automatic != nil {
		extensions = append(extensions, func(mux *http.ServeMux) {
			mux.HandleFunc("GET /v1/runs/{id}/research-job", authorizedOperator(operatorToken, automatic.readJob))
		})
		workers.Add(1)
		go func() {
			defer workers.Done()
			automatic.work(ctx)
		}()
	}
	if archive != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			archive.work(ctx)
		}()
	}
	for _, source := range sources {
		workers.Add(1)
		go func() {
			defer workers.Done()
			source.poll(ctx, e)
		}()
	}
	if memoryPublisher != nil {
		if operatorToken != "" {
			extensions = append(extensions, func(mux *http.ServeMux) {
				mux.HandleFunc("GET /v1/lessons/delivery", authorizedOperator(operatorToken, memoryPublisher.status(e)))
				mux.HandleFunc("GET /v1/lessons/revocations", authorizedOperator(operatorToken, memoryPublisher.revocations(e)))
			})
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			memoryPublisher.work(ctx, e)
		}()
	}
	workers.Add(1)
	go func() {
		defer workers.Done()
		var refresh func(context.Context) error
		if len(sources) != 0 {
			refresh = func(call context.Context) error { return refreshLightAgentSources(call, e, sources) }
		}
		e.work(ctx, location, at, refresh, localRetry, sourceGrace)
	}()
	for range dagWorkers - 1 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			e.workTasks(ctx, localRetry)
		}()
	}
	server := &http.Server{
		Addr: listen, Handler: e.routes(key, operatorToken, extensions...),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- server.ListenAndServe() }()
	select {
	case err := <-served:
		stop()
		workers.Wait()
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := server.Shutdown(shutdown)
		if err != nil {
			_ = server.Close()
		}
		workers.Wait()
		return err
	}
}

func (e engine) work(ctx context.Context, location *time.Location, at time.Time, refresh func(context.Context) error, localRetry ed25519.PrivateKey, sourceGrace time.Duration) {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	startupDeadline := time.Now().Add(sourceGrace)
	var lastDate string
	var refreshedDate string
	for ctx.Err() == nil {
		now := time.Now().In(location)
		date := now.Format(time.DateOnly)
		if date != lastDate && now.Hour()*60+now.Minute() >= at.Hour()*60+at.Minute() {
			var refreshErr error
			if refresh != nil && refreshedDate != date {
				call, cancel := context.WithTimeout(ctx, 15*time.Second)
				refreshErr = refresh(call)
				cancel()
			}
			if refreshErr == nil || !time.Now().Before(startupDeadline) {
				refreshedDate = date
				if refreshErr != nil && ctx.Err() == nil {
					log.Printf("daily trace refresh: %v", refreshErr)
				}
				call, cancel := context.WithTimeout(ctx, 5*time.Second)
				_, err := e.start(call, "daily:"+date)
				cancel()
				if err == nil {
					lastDate = date
				} else if ctx.Err() == nil {
					log.Printf("daily schedule: %v", err)
				}
			}
		}
		if e.tryTask(ctx, localRetry) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}

func (e engine) tryTask(ctx context.Context, localRetry ed25519.PrivateKey) bool {
	call, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	progressed, err := e.stepWithLocalRelease(call, localRetry)
	if err != nil && ctx.Err() == nil {
		log.Printf("worker: %v", err)
	}
	return progressed && err == nil
}

func (e engine) workTasks(ctx context.Context, localRetry ed25519.PrivateKey) {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	for ctx.Err() == nil {
		if e.tryTask(ctx, localRetry) {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}

func (e engine) routes(key ed25519.PrivateKey, operatorToken string, extensions ...func(*http.ServeMux)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := e.db.Ping(r.Context()); err != nil {
			dbError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/traces", e.ingest)
	mux.HandleFunc("POST /v1/runs", e.create)
	mux.HandleFunc("GET /v1/runs", e.runs)
	mux.HandleFunc("GET /v1/runs/{id}", e.status)
	mux.HandleFunc("GET /v1/lessons", e.lessons)
	mux.HandleFunc("GET /v1/strategy", e.strategyStatus)
	mux.HandleFunc("GET /v1/evolution/overview", e.evolutionOverview(key))
	if operatorToken != "" {
		mux.HandleFunc("POST /v1/events", authorizedOperator(operatorToken, e.event))
		mux.HandleFunc("POST /v1/lessons/{id}/revoke", authorizedOperator(operatorToken, e.revokeLesson))
		mux.HandleFunc("GET /v1/observations", authorizedOperator(operatorToken, e.traceObservations))
		mux.HandleFunc("POST /v1/runs/{id}/cancel", authorizedOperator(operatorToken, e.cancel))
		mux.HandleFunc("GET /v1/runs/{id}/progress", authorizedOperator(operatorToken, e.runProgress))
		mux.HandleFunc("POST /v1/strategy/rollback", authorizedOperator(operatorToken, e.changeStrategy("rollback")))
		mux.HandleFunc("POST /v1/strategy/resume", authorizedOperator(operatorToken, e.changeStrategy("resume")))
	}
	if key != nil {
		(releaseRegistry{e, key}).register(mux, operatorToken)
	}
	for _, register := range extensions {
		register(mux)
	}
	timed := http.TimeoutHandler(mux, 8*time.Second, "request timed out")
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v1/code-releases/") && strings.HasSuffix(req.URL.Path, "/artifact") {
			mux.ServeHTTP(w, req)
			return
		}
		timed.ServeHTTP(w, req)
	})
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Print(err)
	}
}

func dbError(w http.ResponseWriter, err error) {
	log.Print(err)
	http.Error(w, "database operation failed", http.StatusServiceUnavailable)
}

func (e engine) ingest(w http.ResponseWriter, r *http.Request) {
	e.recordTrace(w, r, false)
}

func (e engine) ingestTrusted(w http.ResponseWriter, r *http.Request) {
	e.recordTrace(w, r, true)
}

func (e engine) recordTrace(w http.ResponseWriter, r *http.Request, trusted bool) {
	var body struct {
		ID             string `json:"id"`
		Category       string `json:"category"`
		Succeeded      *bool  `json:"succeeded"`
		RetrySucceeded *bool  `json:"retry_succeeded"`
		Operation      string `json:"operation"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !identifier.MatchString(body.ID) || !identifier.MatchString(body.Category) ||
		body.Succeeded == nil || (*body.Succeeded && body.RetrySucceeded != nil) ||
		(body.Operation != "" && (!trusted || body.Operation != fileReadRetryOperation ||
			body.Category != "tool" || body.RetrySucceeded == nil)) {
		http.Error(w, "invalid trace", http.StatusBadRequest)
		return
	}
	var id string
	err := e.db.QueryRow(r.Context(), `INSERT INTO evolution_trace(id,category,succeeded,retry_succeeded,trusted_evidence,operation)
        VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (id) DO UPDATE
		  SET trusted_evidence=evolution_trace.trusted_evidence OR EXCLUDED.trusted_evidence
        WHERE evolution_trace.category=EXCLUDED.category AND evolution_trace.succeeded=EXCLUDED.succeeded
          AND evolution_trace.operation=EXCLUDED.operation
          AND evolution_trace.retry_succeeded IS NOT DISTINCT FROM EXCLUDED.retry_succeeded RETURNING id`,
		body.ID, body.Category, *body.Succeeded, body.RetrySucceeded, trusted, body.Operation).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "trace ID already has different evidence", http.StatusConflict)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

func (e engine) create(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if !identifier.MatchString(key) {
		http.Error(w, "valid Idempotency-Key required", http.StatusBadRequest)
		return
	}
	id, err := e.start(r.Context(), "manual:"+key)
	if err != nil {
		dbError(w, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/v1/runs/%d", id))
	writeJSON(w, http.StatusAccepted, map[string]int64{"id": id})
}

func (e engine) status(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.Error(w, "invalid run ID", http.StatusBadRequest)
		return
	}
	var report []byte
	err = e.db.QueryRow(r.Context(), `SELECT jsonb_build_object(
        'id', r.id, 'trigger', r.trigger_key, 'priority', r.priority,
		'strategy_revision', r.strategy_revision, 'strategy_generation', r.strategy_generation,
        'created_at', r.created_at, 'completed_at', r.completed_at, 'cancelled_at', r.cancelled_at, 'failed_at', r.failed_at,
        'tasks', (SELECT jsonb_object_agg(t.name, to_jsonb(t) - 'run_id' - 'name')
                  FROM evolution_task t WHERE t.run_id=r.id))
        FROM evolution_run r WHERE r.id=$1`, id).Scan(&report)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		dbError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(report))
}
