package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRunProgressQuery(t *testing.T) {
	filter, err := parseRunProgressFilter("after=12&since=2026-12-04T00%3A00%3A00%2B08%3A00&limit=2")
	if err != nil || filter.After != 12 || filter.Limit != 2 || filter.Since == nil ||
		filter.Since.UTC().Format(time.RFC3339) != "2026-12-03T16:00:00Z" {
		t.Fatalf("filter = %+v, err = %v", filter, err)
	}
	for _, query := range []string{"after=-1", "after=1&after=2", "since=today", "limit=0", "limit=201", "unknown=1"} {
		if _, err := parseRunProgressFilter(query); err == nil {
			t.Errorf("invalid query accepted: %s", query)
		}
	}
}

func TestPersistedRunProgress(t *testing.T) {
	dsn := os.Getenv("EVOLVER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set EVOLVER_TEST_DATABASE_URL for PostgreSQL integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	namespace := fmt.Sprintf("evolver_progress_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+namespace); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+namespace+" CASCADE")
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = namespace
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, schema, pgx.QueryExecModeSimpleProtocol); err != nil {
		t.Fatal(err)
	}
	e := engine{db}
	id, err := e.start(ctx, "daily:2026-12-04")
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/v1/runs/%d/progress", id)
	router := http.NewServeMux()
	token := strings.Repeat("r", 32)
	router.HandleFunc("GET /v1/runs/{id}/progress", authorizedOperator(token, e.runProgress))
	read := func(query, credential string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path+query, nil).WithContext(ctx)
		if credential != "" {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("GET %s%s returned %d: %s", path, query, res.Code, res.Body)
		}
		return res
	}
	decode := func(response *httptest.ResponseRecorder) runProgressReport {
		t.Helper()
		var report runProgressReport
		if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	read("", "", http.StatusUnauthorized)
	read("?after=-1", token, http.StatusBadRequest)
	initial := decode(read("", token, http.StatusOK))
	if initial.Run.ID != id || initial.Run.DailyDate != "2026-12-04" || initial.Run.State != "pending" ||
		initial.Automatic != nil || len(initial.Events) != 1 || initial.Events[0].Event != "queued" {
		t.Fatalf("unexpected initial run report: %+v", initial)
	}
	for _, task := range initial.Tasks {
		if task.StartedAt != nil || task.CompletedAt != nil {
			t.Fatalf("pending task already had times: %+v", task)
		}
	}

	if progressed, err := e.step(ctx); !progressed || err != nil {
		t.Fatalf("step: progressed=%t, err=%v", progressed, err)
	}
	page := decode(read("?limit=1&after="+strconv.FormatInt(initial.Cursor, 10), token, http.StatusOK))
	if len(page.Events) != 1 || !page.HasMore || page.Events[0].Stage != "collect" || page.Events[0].Event != "started" {
		t.Fatalf("unexpected task start page: %+v", page)
	}
	next := decode(read("?after="+strconv.FormatInt(page.Cursor, 10), token, http.StatusOK))
	if len(next.Events) != 1 || next.HasMore || next.Events[0].Event != "completed" ||
		next.Events[0].Stage != "collect" || next.Events[0].At.Before(page.Events[0].At) {
		t.Fatalf("unexpected task completion page: %+v", next)
	}
	for _, task := range next.Tasks {
		if task.Name == "collect" && (task.StartedAt == nil || task.CompletedAt == nil || task.State != "completed") {
			t.Fatalf("collection times missing: %+v", task)
		}
	}

	if _, err := db.Exec(ctx, `INSERT INTO evolution_research_job(run_id,category,artifact_path,error)
		VALUES($1,'private_trace', 'private_path', 'private_diagnostic')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE evolution_research_job SET state='running',attempts=1 WHERE run_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := recordRunProgress(ctx, db, id, "automatic", "research_plan", "started", 1); err != nil {
		t.Fatal(err)
	}
	response := read("?after="+strconv.FormatInt(next.Cursor, 10), token, http.StatusOK)
	working := decode(response)
	if strings.Contains(response.Body.String(), "private_") {
		t.Fatal("run progress exposed private automatic job details")
	}
	if working.Automatic == nil || working.Automatic.State != "running" || working.Automatic.Attempts != 1 ||
		len(working.Events) != 3 || working.Events[2].Stage != "research_plan" {
		t.Fatalf("unexpected live automatic report: %+v", working)
	}

	empty := decode(read("?after="+strconv.FormatInt(working.Cursor, 10)+"&since=2200-01-01T00:00:00Z", token, http.StatusOK))
	if len(empty.Events) != 0 || empty.Events == nil || empty.Cursor != working.Cursor {
		t.Fatalf("unexpected empty progress page: %+v", empty)
	}

	if _, err := db.Exec(ctx, `UPDATE evolution_run SET cancelled_at=now() WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	closed := decode(read("?after="+strconv.FormatInt(working.Cursor, 10), token, http.StatusOK))
	if closed.Run.State != "cancelled" || len(closed.Events) != 1 || closed.Events[0].Event != "cancelled" {
		t.Fatalf("missing persisted cancel event: %+v", closed)
	}
}
