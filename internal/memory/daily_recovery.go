package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func dailyMarker(id, version int64) string { return fmt.Sprintf("epoch %d %d", id, version) }

func (w *Worker) recoverPendingDaily(ctx context.Context, id int64, e *conversation.Epoch) error {
	entries, err := listDir(w.files)
	if err != nil {
		return errors.New("list_daily_recovery")
	}
	// ReadDir orders entries by name, which is also civil date order.
	var newest string
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if _, ok := dayFromName(entry.Name(), w.loc); ok && entry.Type().IsRegular() {
			newest = entry.Name()
			break
		}
	}
	if newest == "" {
		return nil
	}
	f, err := openMemoryRead(w.files, newest)
	if err != nil {
		return errors.New("read_pending_daily_marker")
	}
	defer f.Close()
	version := e.MemoryVersion
	prefix := fmt.Appendf(nil, "%s epoch %d ", blockPrefix, id)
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
	if err := w.advanceMemoryVersion(ctx, id, version); err != nil {
		return err
	}
	e.MemoryVersion = version
	return nil
}

func (w *Worker) advanceMemoryVersion(ctx context.Context, id, version int64) error {
	commit, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := w.advance(commit, id, version); err != nil {
		return errors.New("advance_version")
	}
	return nil
}
