package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	dailyArchiveBatch     = 128
	dailyArchiveEventPage = 200
	dailyArchiveMaxEvents = 10_000
)

type dailyArchive struct {
	engine
	directory string
	exported  map[int64]int64
}

type dailyArchiveVersion struct {
	ID     int64
	Cursor int64
}

type dailyArchiveRecord struct {
	Schema int `json:"schema"`
	runProgressReport
}

func newDailyArchive(e engine, directory string) (*dailyArchive, error) {
	if directory == "" {
		return nil, nil
	}
	if !filepath.IsAbs(directory) {
		return nil, errors.New("EVOLVER_DAILY_RECORD_DIR must be an absolute directory")
	}
	directory = filepath.Clean(directory)
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("open daily archive directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("EVOLVER_DAILY_RECORD_DIR must be a directory without a final symlink")
	}
	return &dailyArchive{engine: e, directory: directory, exported: make(map[int64]int64)}, nil
}

func (a *dailyArchive) work(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		pass, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := a.export(pass)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("daily progress archive: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *dailyArchive) export(ctx context.Context) error {
	var lastID int64
	var firstErr error
	for ctx.Err() == nil {
		rows, err := a.db.Query(ctx, `SELECT r.id, COALESCE((
			SELECT ev.id FROM evolution_progress_event ev WHERE ev.run_id=r.id ORDER BY ev.id DESC LIMIT 1
		), 0)
		FROM evolution_run r
		WHERE r.id>$1 AND r.trigger_key LIKE 'daily:%'
		AND (r.completed_at IS NOT NULL OR r.cancelled_at IS NOT NULL OR r.failed_at IS NOT NULL)
		ORDER BY r.id LIMIT $2`, lastID, dailyArchiveBatch)
		if err != nil {
			return errors.Join(firstErr, err)
		}
		versions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[dailyArchiveVersion])
		if err != nil {
			return errors.Join(firstErr, err)
		}
		for _, version := range versions {
			lastID = version.ID
			if ctx.Err() != nil {
				break
			}
			if cursor, ok := a.exported[version.ID]; ok && cursor == version.Cursor {
				continue
			}
			record, err := a.fullRecord(ctx, version.ID)
			if err == nil {
				err = a.publish(record)
			}
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("run %d: %w", version.ID, err)
				}
			} else {
				a.exported[version.ID] = record.Cursor
			}
		}
		if len(versions) < dailyArchiveBatch {
			break
		}
	}
	return errors.Join(firstErr, ctx.Err())
}

func (a *dailyArchive) fullRecord(ctx context.Context, runID int64) (dailyArchiveRecord, error) {
	filter := runProgressFilter{Limit: dailyArchiveEventPage}
	events := make([]runProgressEvent, 0)
	for {
		page, err := a.readRunProgress(ctx, runID, filter)
		if err != nil {
			return dailyArchiveRecord{}, err
		}
		events = append(events, page.Events...)
		if len(events) > dailyArchiveMaxEvents {
			return dailyArchiveRecord{}, errors.New("daily record exceeds 10000 progress events")
		}
		if !page.HasMore {
			page.Events = events
			return dailyArchiveRecord{Schema: 1, runProgressReport: page}, nil
		}
		if page.Cursor <= filter.After {
			return dailyArchiveRecord{}, errors.New("daily archive cursor did not advance")
		}
		filter.After = page.Cursor
	}
}

func (a *dailyArchive) publish(record dailyArchiveRecord) error {
	run := record.Run
	day, err := time.Parse(time.DateOnly, run.DailyDate)
	if err != nil || run.Trigger != "daily" || run.ID <= 0 ||
		(run.State != "completed" && run.State != "cancelled" && run.State != "failed") {
		return errors.New("daily record requires a finished run with a valid daily date")
	}
	// Host timezone changes must not produce another name for the same state.
	record.Run.CreatedAt = run.CreatedAt.UTC()
	record.Run.CompletedAt = archiveUTC(run.CompletedAt)
	record.Run.CancelledAt = archiveUTC(run.CancelledAt)
	record.Run.FailedAt = archiveUTC(run.FailedAt)
	for i := range record.Tasks {
		record.Tasks[i].StartedAt = archiveUTC(record.Tasks[i].StartedAt)
		record.Tasks[i].CompletedAt = archiveUTC(record.Tasks[i].CompletedAt)
	}
	for i := range record.Events {
		record.Events[i].At = record.Events[i].At.UTC()
	}
	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	sum := sha256.Sum256(payload)
	name := fmt.Sprintf("daily-%s-run-%d-e%d-%x.json", day.Format(time.DateOnly), run.ID, record.Cursor, sum)
	return writeImmutableDailyArchive(filepath.Join(a.directory, name), payload)
}

func archiveUTC(timestamp *time.Time) *time.Time {
	if timestamp == nil {
		return nil
	}
	utc := timestamp.UTC()
	return &utc
}

// The hard link publishes a synced file atomically and refuses to replace an
// existing name. After a restart, a byte-identical record requires no write.
func writeImmutableDailyArchive(destination string, data []byte) error {
	if err := compareDailyArchive(destination, data); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(destination)
	temp, err := os.CreateTemp(parent, ".daily-archive-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}
	if err := os.Link(temp.Name(), destination); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return compareDailyArchive(destination, data)
		}
		return fmt.Errorf("publish without replace: %w", err)
	}
	if runtime.GOOS == "windows" {
		// NTFS publishes the link atomically. Go does not expose a Windows
		// directory handle that can be flushed with File.Sync.
		return nil
	}
	directory, err := os.Open(parent)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func compareDailyArchive(filename string, expected []byte) error {
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	conflict := errors.New("daily archive destination already contains an unrelated file")
	if !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
		return conflict
	}
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return conflict
	}
	actual, err := io.ReadAll(io.LimitReader(file, int64(len(expected))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, expected) {
		return conflict
	}
	return nil
}
