package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"time"

	"flashclaw/internal/conversation"
)

func dailyMarker(id, version int64) string { return fmt.Sprintf("epoch %d %d", id, version) }

func (job EpochJob) markerPrefix() string {
	if job.SourceID == "" {
		return fmt.Sprintf("epoch %d ", job.ID)
	}
	return fmt.Sprintf("feishu-epoch-v1 %s %d ", job.SourceID, job.ID)
}

func (job EpochJob) marker(version int64) string {
	if job.SourceID == "" {
		return dailyMarker(job.ID, version)
	}
	return job.markerPrefix() + strconv.FormatInt(version, 10)
}

func (w *Worker) recoverPendingDaily(ctx context.Context, job EpochJob, e *conversation.Epoch) error {
	name, err := w.dailyRecoveryFile(ctx, job)
	if err != nil || name == "" {
		return err
	}
	f, err := openMemoryRead(w.files, name)
	if errors.Is(err, fs.ErrNotExist) && job.DailyCommit != nil {
		// The app may have stopped after recording the day but before creating it.
		return nil
	}
	if err != nil {
		return errors.New("read_pending_daily_marker")
	}
	defer f.Close()
	version := e.MemoryVersion
	prefix := []byte(blockPrefix + " " + job.markerPrefix())
	err = scanMemoryLines(f, func(line []byte) bool {
		line = bytes.TrimSuffix(line, []byte("\n"))
		raw, ok := bytes.CutPrefix(line, prefix)
		if !ok {
			return true
		}
		raw, ok = bytes.CutSuffix(raw, []byte(" -->"))
		if !ok {
			return true
		}
		v, err := strconv.ParseInt(string(raw), 10, 64)
		if err == nil && v > version && v <= e.CurrentVersion && string(raw) == strconv.FormatInt(v, 10) {
			version = v
		}
		return true
	})
	if err != nil {
		return errors.New("read_pending_daily_marker")
	}
	if version == e.MemoryVersion {
		return nil
	}
	if err := syncMemoryFile(w.files, f); err != nil {
		return errors.New("sync_pending_daily_marker")
	}
	if err := job.advanceMemoryVersion(ctx, version); err != nil {
		return err
	}
	e.MemoryVersion = version
	return nil
}

func (w *Worker) dailyRecoveryFile(ctx context.Context, job EpochJob) (string, error) {
	if job.DailyCommit != nil {
		read, stop := context.WithTimeout(ctx, 2*time.Second)
		day, err := job.DailyCommit(read, job.ID)
		stop()
		if err != nil {
			return "", errors.New("read_daily_commit")
		}
		if day != "" {
			name := day + ".md"
			if _, ok := dayFromName(name, w.loc); !ok {
				return "", errors.New("invalid_daily_commit")
			}
			return name, nil
		}
	}
	entries, err := listDir(w.files)
	if err != nil {
		return "", errors.New("list_daily_recovery")
	}
	// ReadDir orders entries by name, which is also civil date order.
	for _, entry := range slices.Backward(entries) {
		if _, ok := dayFromName(entry.Name(), w.loc); ok && entry.Type().IsRegular() {
			return entry.Name(), nil
		}
	}
	return "", nil
}

func (job EpochJob) advanceMemoryVersion(ctx context.Context, version int64) error {
	commit, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := job.Advance(commit, job.ID, version); err != nil {
		return errors.New("advance_version")
	}
	return nil
}
