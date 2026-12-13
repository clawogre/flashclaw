package memory

import (
	"context"
	"fmt"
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
	if w.workspaceRollups == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	pending := make(map[string]bool)
	blocked := make(map[string]bool)
	days, err := w.workspaceRollups.recoverDaily(ctx)
	if err != nil {
		w.log.Error("Resume workspace daily publications before rollups failed")
		return
	}
	for _, day := range days {
		date, ok := dayFromName(day+".md", w.loc)
		if !ok {
			w.log.Error("Invalid pending workspace daily publication date")
			return
		}
		blocked[day] = true
		pending[weekName(date)] = true
	}
	files, err := w.openPeriods(false)
	if err != nil {
		w.log.Error("Open memory periods failed")
		return
	}
	if files == nil {
		return
	}
	defer files.Close()
	entries, err := listDir(files)
	if err != nil {
		w.log.Error("List memory periods failed")
		return
	}
	for _, f := range entries {
		if ctx.Err() != nil {
			return
		}
		d, ok := dayFromName(f.Name(), w.loc)
		if !ok || d.Before(w.firstDay) || !d.Before(today) {
			continue
		}
		target := weekName(d)
		if blocked[d.Format(time.DateOnly)] {
			w.logRollupDeferred("week", f.Name(), target, "daily_publication_pending")
			continue
		}
		if err := w.workspaceRollup(ctx, "week", f.Name(), target); err != nil {
			pending[target] = true
			w.log.Error("Memory weekly rollup failed", memoryFailureFields(err, zap.String("period", f.Name()))...)
		}
	}
	entries, err = listDir(files)
	if err != nil {
		w.log.Error("List memory weeks failed")
		return
	}
	for _, f := range entries {
		if ctx.Err() != nil {
			return
		}
		start, ok := weekFromName(f.Name(), w.loc)
		if !ok || start.Before(w.firstWeek) || start.AddDate(0, 0, 7).After(today) {
			continue
		}
		target := start.Format("2006-01") + ".md"
		if pending[f.Name()] {
			w.logRollupDeferred("month", f.Name(), target, "weekly_inputs_incomplete")
			continue
		}
		if err := w.workspaceRollup(ctx, "month", f.Name(), target); err != nil {
			w.log.Error("Memory monthly rollup failed", memoryFailureFields(err, zap.String("period", f.Name()))...)
		}
	}
}

func (w *Worker) logRollupDeferred(kind, source, target, reason string) {
	w.log.Debug("memory rollup", zap.String("rollup_kind", kind), zap.String("source", source), zap.String("target", target),
		zap.String("stage", "selection"), zap.String("outcome", "deferred"), zap.String("reason", reason))
}

type rollupInput struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	NewNotes string `json:"source_notes"`
	Existing string `json:"existing_target"`
}
