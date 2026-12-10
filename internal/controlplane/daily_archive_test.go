package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestImmutableDailyArchive(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "daily.json")
	expected := []byte("{\"schema\":1}\n")
	if err := writeImmutableDailyArchive(path, expected); err != nil {
		t.Fatal(err)
	}
	previous, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeImmutableDailyArchive(path, expected); err != nil {
		t.Fatalf("same record %v", err)
	}
	if err := writeImmutableDailyArchive(path, []byte("{\"schema\":2}\n")); err == nil {
		t.Fatal("replaced a conflicting file")
	}
	current, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(previous, current) || !previous.ModTime().Equal(current.ModTime()) {
		t.Fatal("an existing archive was rewritten")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(expected, got) {
		t.Fatalf("existing archive altered: %q, %v", got, err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected temporary archives: %v, %v", entries, err)
	}
}

func TestDailyArchiveCatchupAndLaterProgress(t *testing.T) {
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
	namespace := fmt.Sprintf("evolver_archive_test_%d", time.Now().UnixNano())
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
	directory := t.TempDir()
	freshArchive := func() *dailyArchive {
		t.Helper()
		archive, err := newDailyArchive(e, directory)
		if err != nil {
			t.Fatal(err)
		}
		return archive
	}
	files := func() []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(directory, "daily-*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	finish := func() {
		t.Helper()
		for range len(workflow) {
			progressed, err := e.step(ctx)
			if !progressed || err != nil {
				t.Fatalf("step: %t, %v", progressed, err)
			}
		}
	}
	if _, err := e.start(ctx, "manual:private-key"); err != nil {
		t.Fatal(err)
	}
	finish()
	runID, err := e.start(ctx, "daily:2026-12-04")
	if err != nil {
		t.Fatal(err)
	}
	archive := freshArchive()
	if err := archive.export(ctx); err != nil || len(files()) != 0 {
		t.Fatalf("exported manual or unfinished run: %v, %v", files(), err)
	}
	finish()

	if err := archive.export(ctx); err != nil {
		t.Fatal(err)
	}
	baseline := files()
	if len(baseline) != 1 || !strings.Contains(filepath.Base(baseline[0]), fmt.Sprintf("daily-2026-12-04-run-%d-", runID)) {
		t.Fatalf("unexpected baseline archives: %v", baseline)
	}
	record := func(path string) dailyArchiveRecord {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("private")) {
			t.Fatal("archive exposed a private trace, identifier, path, or error")
		}
		var report dailyArchiveRecord
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	initial := record(baseline[0])
	if initial.Schema != 1 || initial.Run.Trigger != "daily" || initial.Run.State != "completed" ||
		initial.Automatic != nil || initial.HasMore || len(initial.Events) == 0 {
		t.Fatalf("unexpected baseline report: %+v", initial)
	}
	if err := freshArchive().export(ctx); err != nil || len(files()) != 1 {
		t.Fatalf("restart re-exported an unchanged run: %v, %v", files(), err)
	}

	exec(`INSERT INTO evolution_research_job(run_id,category,artifact_path,error)
		VALUES($1,'private-data','private-path','private-error')`, runID)
	exec(`UPDATE evolution_research_job SET state='running',attempts=1 WHERE run_id=$1`, runID)
	exec(`SELECT record_evolution_progress_event($1,'automatic','experiment','started',1)
		FROM generate_series(1, 205)`, runID)
	exec(`UPDATE evolution_research_job SET state='completed',selected='private-candidate' WHERE run_id=$1`, runID)
	if err := archive.export(ctx); err != nil {
		t.Fatal(err)
	}
	published := files()
	if len(published) != 2 {
		t.Fatalf("later job state did not create an immutable revision: %v", published)
	}
	for _, path := range published {
		later := record(path)
		if path == baseline[0] {
			if later.Cursor != initial.Cursor || later.Automatic != nil {
				t.Fatal("initial archive changed")
			}
			continue
		}
		if later.Cursor <= initial.Cursor || later.HasMore || len(later.Events) != len(initial.Events)+208 ||
			later.Automatic == nil || later.Automatic.State != "completed" || !later.Automatic.Selected {
			t.Fatalf("later archive missed the automatic result or paginated events")
		}
	}
}
