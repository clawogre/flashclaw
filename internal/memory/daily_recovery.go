package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func pendingDailyName(id int64) string { return fmt.Sprintf("daily-epoch-%d.pending", id) }

func dailyMarker(id, version int64) string { return fmt.Sprintf("epoch %d %d", id, version) }

// savePendingDaily records where to check the Markdown commit marker before
// appending it. The checkpoint alone is not proof that the append happened.
func (w *Worker) savePendingDaily(id int64, day string, version int64) error {
	name := pendingDailyName(id)
	tmp := name + ".tmp"
	if err := removeIfPresent(w.state, tmp); err != nil {
		return err
	}
	f, err := w.state.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer w.state.Remove(tmp)
	defer f.Close()
	if _, err := fmt.Fprintf(f, "%s %d", day, version); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := w.state.Rename(tmp, name); err != nil {
		return err
	}
	return syncDir(w.state)
}

func removeIfPresent(root *os.Root, name string) error {
	err := root.Remove(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (w *Worker) removePendingDaily(id int64) error {
	if err := removeIfPresent(w.state, pendingDailyName(id)); err != nil {
		return errors.New("remove_pending_daily")
	}
	return nil
}

func (w *Worker) recoverPendingDaily(ctx context.Context, id int64, e *conversation.Epoch) error {
	ref, err := readText(w.state, pendingDailyName(id), 64)
	if err != nil {
		return errors.New("read_pending_daily")
	}
	if ref == "" {
		return nil
	}
	day, rawVersion, _ := strings.Cut(ref, " ")
	version, err := strconv.ParseInt(rawVersion, 10, 64)
	if _, valid := dayFromName(day, time.UTC); !valid || err != nil || version <= 0 || version > e.CurrentVersion {
		return errors.New("invalid_pending_daily")
	}
	if version > e.MemoryVersion {
		committed, err := confirmPendingDaily(w.files, day, dailyMarker(id, version))
		if err != nil {
			return err
		}
		if committed {
			if err := w.advanceMemoryVersion(ctx, id, version); err != nil {
				return err
			}
			e.MemoryVersion = version
		}
	}
	return w.removePendingDaily(id)
}

// confirmPendingDaily checks and syncs the same file: finding a marker is
// insufficient if the previous append returned before syncing it successfully.
func confirmPendingDaily(root *os.Root, day, marker string) (bool, error) {
	f, err := openMemoryRead(root, day)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("read_pending_daily_marker")
	}
	defer f.Close()
	// Detect a missing marker even if a torn append left an invalid UTF-8 tail.
	// Allow for the last append growing the file beyond the model input cap.
	b, err := readMemoryBytes(f, requestBudget+outputBudget+128)
	if err != nil {
		return false, errors.New("read_pending_daily_marker")
	}
	if !hasBlock(string(b), marker) {
		return false, nil
	}
	if err := f.Sync(); err != nil {
		return false, errors.New("sync_pending_daily_marker")
	}
	if err := syncDir(root); err != nil {
		return false, errors.New("sync_pending_daily_marker")
	}
	return true, nil
}

func (w *Worker) advanceMemoryVersion(ctx context.Context, id, version int64) error {
	commit, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := w.advance(commit, id, version); err != nil {
		return errors.New("advance_version")
	}
	return nil
}
