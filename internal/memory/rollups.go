package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"
)

func civilDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}
func monday(t time.Time) time.Time { return civilDay(t).AddDate(0, 0, -(int(t.Weekday())+6)%7) }
func weekName(t time.Time) string {
	m := monday(t)
	_, week := m.ISOWeek()
	return fmt.Sprintf("%s-w%02d.md", m.Format("2006-01"), week)
}
func dayFromName(name string, loc *time.Location) (time.Time, bool) {
	s, ok := strings.CutSuffix(name, ".md")
	if !ok {
		return time.Time{}, false
	}
	d, err := time.ParseInLocation(time.DateOnly, s, loc)
	return d, err == nil && d.Format(time.DateOnly) == s
}
func weekFromName(name string, loc *time.Location) (time.Time, bool) {
	if len(name) != 14 || !strings.HasSuffix(name, ".md") {
		return time.Time{}, false
	}
	d, err := time.ParseInLocation("2006-01", name[:7], loc)
	if err != nil {
		return time.Time{}, false
	}
	for i := 0; i < 31 && d.Format("2006-01") == name[:7]; i, d = i+1, d.AddDate(0, 0, 1) {
		if d.Weekday() == time.Monday && weekName(d) == name {
			return d, true
		}
	}
	return time.Time{}, false
}

// rollups catches up closed Markdown periods in date order. Failed daily rollups
// hold their weekly source open so the month never consumes an incomplete week.
func (w *Worker) rollups(ctx context.Context, today time.Time) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	entries, err := listDir(w.files)
	if err != nil {
		w.log.Error("List memory periods failed")
		return
	}
	pending := make(map[string]bool)
	for _, f := range entries {
		if ctx.Err() != nil {
			return
		}
		d, ok := dayFromName(f.Name(), w.loc)
		if !ok || !d.Before(today) {
			continue
		}
		target := weekName(d)
		if err := w.rollup(ctx, "week", f.Name(), target); err != nil {
			pending[target] = true
			w.log.Error("Memory weekly rollup failed", zap.String("period", f.Name()), zap.String("stage", err.Error()))
		}
	}
	entries, err = listDir(w.files)
	if err != nil {
		w.log.Error("List memory weeks failed")
		return
	}
	for _, f := range entries {
		if ctx.Err() != nil {
			return
		}
		start, ok := weekFromName(f.Name(), w.loc)
		if !ok || start.AddDate(0, 0, 7).After(today) || pending[f.Name()] {
			continue
		}
		if err := w.rollup(ctx, "month", f.Name(), start.Format("2006-01")+".md"); err != nil {
			w.log.Error("Memory monthly rollup failed", zap.String("period", f.Name()), zap.String("stage", err.Error()))
		}
	}
}

type rollupInput struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	NewNotes string `json:"source_notes"`
	Existing string `json:"existing_target"`
}

func (w *Worker) rollup(ctx context.Context, kind, source, target string) error {
	checkpoint := kind + "-" + source + ".done"
	if _, err := w.state.Lstat(checkpoint); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errors.New("read_period_checkpoint")
	}
	notes, err := readText(w.files, source, requestBudget)
	if err != nil {
		return stage("read_period_source", err)
	}
	if strings.TrimSpace(notes) == "" {
		return nil
	}
	existing, err := readText(w.files, target, requestBudget)
	if err != nil {
		return stage("read_period_target", err)
	}
	marker := kind + " " + source
	if !hasBlock(existing, marker) {
		addition, err := w.request(ctx, kind, rollupInput{Source: source, Target: target, NewNotes: notes, Existing: existing})
		if err != nil {
			return err
		}
		if addition != "" {
			if err := appendBlock(w.files, target, marker, addition); err != nil {
				return errors.New("append_period")
			}
		}
	}
	f, err := w.state.OpenFile(checkpoint, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("create_period_checkpoint")
	}
	if err := f.Close(); err != nil {
		return errors.New("close_period_checkpoint")
	}
	if err := syncDir(w.state); err != nil {
		return errors.New("sync_period_checkpoint")
	}
	return nil
}
