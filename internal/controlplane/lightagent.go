package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type lightAgent struct {
	endpoint *url.URL
	pages    *url.URL
	source   string
	token    string
	client   *http.Client
}

func newLightAgent(base, source, token string) (*lightAgent, error) {
	if base == "" {
		return nil, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "https" && (u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1" && u.Hostname() != "::1"))) {
		return nil, errors.New("LIGHT_AGENT_URL must use HTTPS or loopback HTTP")
	}
	if !identifier.MatchString(source) {
		return nil, errors.New("LIGHT_AGENT_SOURCE must be a stable instance identifier")
	}
	history := u.JoinPath("v1", "trace", "history")
	history.RawQuery = "limit=100"
	return &lightAgent{history, u.JoinPath("v1", "trace", "history", "page"), source, token, &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func lightAgentSources(primary *lightAgent, filename string) ([]*lightAgent, error) {
	sources := make([]*lightAgent, 0, 4)
	seen := map[string]bool{}
	if primary != nil {
		sources = append(sources, primary)
		seen[primary.source] = true
	}
	if filename == "" {
		return sources, nil
	}
	var extra []struct {
		ID       string `json:"id"`
		URL      string `json:"url"`
		TokenEnv string `json:"token_env"`
	}
	if err := readJSONFile(filename, 64<<10, &extra); err != nil {
		return nil, err
	}
	if extra == nil {
		return nil, errors.New("Light Agent sources must be a JSON array")
	}
	if len(extra)+len(sources) > 16 {
		return nil, errors.New("at most 16 Light Agent sources are supported")
	}
	for _, item := range extra {
		if !identifier.MatchString(item.ID) || seen[item.ID] || item.URL == "" {
			return nil, errors.New("each Light Agent source needs a unique valid ID and URL")
		}
		var token string
		if item.TokenEnv != "" {
			token = os.Getenv(item.TokenEnv)
			if token == "" {
				return nil, fmt.Errorf("authentication is unavailable for Light Agent source %q", item.ID)
			}
		}
		source, err := newLightAgent(item.URL, item.ID, token)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
		seen[item.ID] = true
	}
	return sources, nil
}

func refreshLightAgentSources(ctx context.Context, e engine, sources []*lightAgent) error {
	results := make(chan error, len(sources))
	for _, source := range sources {
		go func() {
			err := source.collect(ctx, e)
			if err != nil {
				err = fmt.Errorf("%s: %w", source.source, err)
			}
			results <- err
		}()
	}
	var err error
	for range sources {
		err = errors.Join(err, <-results)
	}
	return err
}

type lightAgentRecord struct {
	ID        *int64           `json:"id"`
	Timestamp json.RawMessage  `json:"ts"`
	Status    string           `json:"status"`
	Spans     []lightAgentSpan `json:"spans"`
}

type lightAgentSpan struct {
	ID         *int64 `json:"id"`
	Name       string `json:"name"`
	Status     int    `json:"status"`
	ParentID   *int64 `json:"parent_id"`
	StepID     *int64 `json:"step_id"`
	DurationMS *int64 `json:"duration_ms"`
	TokensIn   *int64 `json:"tokens_in"`
	TokensOut  *int64 `json:"tokens_out"`
}

type traceMetrics struct {
	Source     string `json:"source"`
	Task       string `json:"task"`
	Stage      string `json:"stage"`
	Span       string `json:"span"`
	Parent     string `json:"parent,omitempty"`
	Step       *int64 `json:"step,omitempty"`
	Elapsed    *int64 `json:"elapsed_ms,omitempty"`
	TokensIn   *int64 `json:"tokens_in,omitempty"`
	TokensOut  *int64 `json:"tokens_out,omitempty"`
	RecordedMS *int64 `json:"recorded_ms,omitempty"`
}

func boundedMetric(n *int64, minimum, maximum int64) *int64 {
	if n == nil || *n < minimum || *n > maximum {
		return nil
	}
	return n
}

func nativeIdentity(value string) string {
	return fmt.Sprintf("la-%x", sha256.Sum256([]byte(value)))
}

func spanObservation(source, task string, span lightAgentSpan) (trace, bool) {
	if span.ID == nil || *span.ID <= 0 || (span.Status != 1 && span.Status != -1) {
		return trace{}, false
	}
	var category, stage string
	switch {
	case span.Name == "task.run":
		category, stage = "task", "task"
	case span.Name == "llm.plan":
		category, stage = "planning", "planning"
	case span.Name == "workflow.step":
		category, stage = "workflow", "workflow"
	case span.Name == "evolver.file_read.retry":
		category, stage = "tool", "retry"
	case strings.HasPrefix(span.Name, "tool."):
		// Persist a coarse stage, even if a remote endpoint provides a tool
		// label containing workspace details or a user-chosen tool name.
		category, stage = "tool", "tool"
	default:
		return trace{}, false
	}
	id := nativeIdentity(task + "\x00span\x00" + strconv.FormatInt(*span.ID, 10))
	metrics := traceMetrics{Source: source, Task: task, Stage: stage, Span: id,
		Step:    boundedMetric(span.StepID, 1, 1<<31-1),
		Elapsed: boundedMetric(span.DurationMS, 0, 30*24*time.Hour.Milliseconds())}
	if span.ParentID != nil && *span.ParentID > 0 && *span.ParentID != *span.ID {
		metrics.Parent = nativeIdentity(task + "\x00span\x00" + strconv.FormatInt(*span.ParentID, 10))
	}
	if stage == "task" {
		metrics.TokensIn = boundedMetric(span.TokensIn, 0, 1<<31-1)
		metrics.TokensOut = boundedMetric(span.TokensOut, 0, 1<<31-1)
	}
	return trace{ID: id, Category: category, Succeeded: span.Status == 1, Metrics: &metrics}, true
}

func (a *lightAgent) fetch(ctx context.Context) ([]trace, error) {
	data, status, err := a.get(ctx, a.endpoint)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("Light Agent trace HTTP status %d", status)
	}
	var records []lightAgentRecord
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	return a.normalize(records), nil
}

func (a *lightAgent) get(ctx context.Context, endpoint *url.URL) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, 0, err
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	response, err := a.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, response.StatusCode, nil
	}
	const maxBytes = 32 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if len(data) > maxBytes {
		return nil, 0, errors.New("Light Agent trace response exceeds size limit")
	}
	return data, response.StatusCode, nil
}

func (a *lightAgent) normalize(records []lightAgentRecord) []trace {
	return a.normalizeVersion(records, 1)
}

func (a *lightAgent) normalizeVersion(records []lightAgentRecord, version int) []trace {
	rows := make([]trace, 0, len(records))
	source := nativeIdentity("source\x00" + a.source)
	for _, r := range records {
		if r.ID == nil || *r.ID < 0 || len(r.Timestamp) == 0 || string(r.Timestamp) == "null" {
			continue
		}
		identity := a.source + "\x00" + strconv.FormatInt(*r.ID, 10) + "\x00" + string(r.Timestamp)
		task := nativeIdentity(identity)
		var timestamp int64
		var recorded *int64
		if version == 2 && json.Unmarshal(r.Timestamp, &timestamp) == nil {
			recorded = boundedMetric(&timestamp, 946684800000, 4133980800000)
		}
		for _, span := range r.Spans {
			if version == 2 {
				if observed, ok := spanObservation(source, task, span); ok {
					observed.Metrics.RecordedMS = recorded
					rows = append(rows, observed)
				}
			}
			if span.Name != "evolver.file_read.retry" || span.ID == nil || *span.ID <= 0 ||
				(span.Status != -1 && span.Status != 1) {
				continue
			}
			recovered := span.Status == 1
			digest := sha256.Sum256([]byte(identity + "\x00retry\x00" + strconv.FormatInt(*span.ID, 10)))
			rows = append(rows, trace{ID: fmt.Sprintf("la-%x", digest), Category: "tool", RetrySucceeded: &recovered})
		}
		var category string
		switch r.Status {
		case "DONE":
			category = "completed"
		case "TIMEOUT":
			category = "timeout"
		case "FAILED":
			category = "runtime"
			for _, span := range r.Spans {
				if span.Status != -1 {
					continue
				}
				if span.Name == "llm.plan" {
					category = "planning"
				}
				if strings.HasPrefix(span.Name, "tool.") {
					category = "tool"
				}
			}
		default:
			continue
		}
		digest := sha256.Sum256([]byte(identity + "\x00" + r.Status))
		rows = append(rows, trace{ID: fmt.Sprintf("la-%x", digest), Category: category, Succeeded: r.Status == "DONE"})
	}
	return rows
}

var errLegacyTraceHistory = errors.New("Light Agent does not support trace pagination")

type nativeTracePage struct {
	Records []lightAgentRecord `json:"records"`
	Next    string             `json:"next_cursor"`
	More    *bool              `json:"has_more"`
	Skipped int                `json:"skipped_records"`
	Version int                `json:"version"`
}

func (a *lightAgent) fetchPage(ctx context.Context, cursor string) (nativeTracePage, error) {
	var page nativeTracePage
	urlCopy := *a.pages
	query := urlCopy.Query()
	query.Set("limit", "100")
	if cursor != "" {
		query.Set("after", cursor)
	}
	query.Set("version", "2")
	urlCopy.RawQuery = query.Encode()
	data, status, err := a.get(ctx, &urlCopy)
	if err == nil && status == http.StatusBadRequest {
		query.Del("version")
		urlCopy.RawQuery = query.Encode()
		data, status, err = a.get(ctx, &urlCopy)
	}
	if err != nil {
		return page, err
	}
	switch status {
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return page, errLegacyTraceHistory
	case http.StatusConflict:
		return page, errors.New("Light Agent journal cursor expired; retained position requires operator reconciliation")
	case http.StatusOK:
	default:
		return page, fmt.Errorf("Light Agent trace page HTTP status %d", status)
	}
	// Legacy servers can match /history/page to the /history prefix and
	// return the array-shaped legacy response with HTTP 200.
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		if err := json.Unmarshal(data, &page.Records); err != nil {
			return page, err
		}
		return page, errLegacyTraceHistory
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return page, err
	}
	if (page.Version != 0 && page.Version != 1 && page.Version != 2) ||
		page.Records == nil || page.More == nil || len(page.Records) > 100 || len(page.Next) > 512 || page.Skipped < 0 ||
		((len(page.Records) > 0 || *page.More) && (page.Next == "" || page.Next == cursor)) ||
		(cursor != "" && page.Next == "") {
		return page, errors.New("invalid or non-advancing Light Agent trace page")
	}
	return page, nil
}

func (a *lightAgent) collect(ctx context.Context, e engine) error {
	cursor := ""
	var endpoint string
	location := a.pages.String()
	err := e.db.QueryRow(ctx, "SELECT cursor, endpoint FROM evolution_trace_cursor WHERE source=$1", a.source).
		Scan(&cursor, &endpoint)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if endpoint != "" && endpoint != location {
		return errors.New("Light Agent source ID is already bound to another journal endpoint")
	}
	for range 8 {
		page, err := a.fetchPage(ctx, cursor)
		if errors.Is(err, errLegacyTraceHistory) && cursor == "" {
			rows := a.normalize(page.Records)
			if page.Records == nil {
				rows, err = a.fetch(ctx)
				if err != nil {
					return err
				}
			}
			return pgx.BeginFunc(ctx, e.db, func(tx pgx.Tx) error { return storeTraces(ctx, tx, rows) })
		}
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, e.db, func(tx pgx.Tx) error {
			var saved string
			err := tx.QueryRow(ctx, `INSERT INTO evolution_trace_cursor(source, endpoint, cursor)
				SELECT $1, $2, $3 WHERE $4::text='' OR EXISTS (SELECT 1 FROM evolution_trace_cursor WHERE source=$1)
				ON CONFLICT(source) DO UPDATE SET cursor=EXCLUDED.cursor
				WHERE evolution_trace_cursor.endpoint=EXCLUDED.endpoint AND evolution_trace_cursor.cursor=$4
				RETURNING cursor`, a.source, location, page.Next, cursor).Scan(&saved)
			if err != nil {
				return err
			}
			return storeTraces(ctx, tx, a.normalizeVersion(page.Records, page.Version))
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // Another collector moved this source forward.
		}
		if err != nil {
			return err
		}
		if page.Skipped != 0 {
			log.Printf("Light Agent journal %s skipped %d malformed records", a.source, page.Skipped)
		}
		cursor = page.Next
		if !*page.More {
			return nil
		}
	}
	return nil // Bound one polling interval; the next tick resumes the backlog.
}

func storeTraces(ctx context.Context, tx pgx.Tx, rows []trace) error {
	if len(rows) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, row := range rows {
		var metrics []byte
		if row.Metrics != nil {
			var err error
			metrics, err = json.Marshal(row.Metrics)
			if err != nil {
				return err
			}
		}
		batch.Queue(`INSERT INTO evolution_trace(id,category,succeeded,retry_succeeded,metrics) VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT(id) DO NOTHING`, row.ID, row.Category, row.Succeeded, row.RetrySucceeded, metrics)
	}
	return tx.SendBatch(ctx, batch).Close()
}

func (a *lightAgent) poll(ctx context.Context, e engine) {
	ticks := time.NewTicker(30 * time.Second)
	defer ticks.Stop()
	for ctx.Err() == nil {
		call, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := a.collect(call, e)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("Light Agent trace collection %s: %v", a.source, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}
