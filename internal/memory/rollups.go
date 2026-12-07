package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"
	"unicode/utf8"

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

// RollupState stores workspace activation and completed source files.
type RollupState interface {
	ActivateMemoryRollups(context.Context, string, string) (string, string, error)
	MemoryRollupDone(context.Context, string, string) (bool, error)
	CompleteMemoryRollup(context.Context, string, string) error
}

// ActivateRollups initializes the boundary before the worker starts.
func (w *Worker) ActivateRollups(ctx context.Context, state RollupState, now time.Time) error {
	day := civilDay(now.In(w.loc))
	firstDay, firstWeek, err := state.ActivateMemoryRollups(ctx, day.Format(time.DateOnly), monday(day).Format(time.DateOnly))
	if err != nil {
		return err
	}
	d, dayErr := time.ParseInLocation(time.DateOnly, firstDay, w.loc)
	m, weekErr := time.ParseInLocation(time.DateOnly, firstWeek, w.loc)
	if dayErr != nil || weekErr != nil || !m.Equal(monday(d)) {
		return errors.New("invalid memory rollup activation")
	}
	w.rollupState, w.firstDay, w.firstWeek = state, d, m
	return nil
}

// rollups catches up closed Markdown periods in date order. Failed daily rollups
// hold their weekly source open so the month never consumes an incomplete week.
func (w *Worker) rollups(ctx context.Context, today time.Time) {
	if w.rollupState == nil && w.workspaceRollups == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	pending := make(map[string]bool)
	blocked := make(map[string]bool)
	if w.workspaceRollups != nil {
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
	}
	entries, err := listDir(w.files)
	if err != nil {
		w.log.Error("List memory periods failed")
		return
	}
	for _, f := range entries {
		if ctx.Err() != nil {
			return
		}
		d, ok := dayFromName(f.Name(), w.loc)
		if !ok || d.Before(w.firstDay) || !d.Before(today) || blocked[d.Format(time.DateOnly)] {
			continue
		}
		target := weekName(d)
		if err := w.rollup(ctx, "week", f.Name(), target); err != nil {
			pending[target] = true
			w.log.Error("Memory weekly rollup failed", memoryFailureFields(err, zap.String("period", f.Name()))...)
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
		if !ok || start.Before(w.firstWeek) || start.AddDate(0, 0, 7).After(today) || pending[f.Name()] {
			continue
		}
		if err := w.rollup(ctx, "month", f.Name(), start.Format("2006-01")+".md"); err != nil {
			w.log.Error("Memory monthly rollup failed", memoryFailureFields(err, zap.String("period", f.Name()))...)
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
	if w.workspaceRollups != nil {
		return w.workspaceRollup(ctx, kind, source, target)
	}
	done, err := w.rollupState.MemoryRollupDone(ctx, kind, source)
	if err != nil {
		return errors.New("read_period_checkpoint")
	}
	if done {
		return nil
	}
	marker := kind + " " + source
	existing, committed, err := w.readRollupTarget(target, marker)
	if err != nil {
		return stage("read_period_target", err)
	}
	if !committed {
		notes, err := readText(w.files, source, requestBudget)
		if err != nil {
			return stage("read_period_source", err)
		}
		if strings.TrimSpace(notes) == "" {
			return nil
		}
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
	if err := w.rollupState.CompleteMemoryRollup(ctx, kind, source); err != nil {
		return errors.New("save_period_checkpoint")
	}
	return nil
}

func (w *Worker) readRollupTarget(target, marker string) (string, bool, error) {
	f, err := openMemoryRead(w.files, target)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	// An append can put the target over the model-input limit before the DB commit.
	want := []byte(markerLine(marker))
	var committed bool
	err = scanMemoryLines(f, func(line []byte) bool {
		if withoutLF, ok := bytes.CutSuffix(line, []byte("\n")); ok {
			line = bytes.TrimSuffix(withoutLF, []byte("\r"))
		}
		committed = bytes.Equal(line, want)
		return !committed
	})
	if err != nil {
		return "", false, err
	}
	if committed {
		return "", true, syncMemoryFile(w.files, f)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", false, err
	}
	b, err := readMemoryBytes(f, requestBudget)
	if err != nil {
		return "", false, err
	}
	if !utf8.Valid(b) {
		return "", false, errors.New("memory file is not UTF-8")
	}
	return string(b), false, nil
}
