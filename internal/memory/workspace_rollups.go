package memory

import (
	"context"
	"errors"
	"strings"
	"time"

	"flashclaw/internal/storage/sqlite"
)

type workspaceRollups struct {
	store        *sqlite.Store
	recoverDaily func(context.Context) ([]string, error)
}

// activateWorkspaceRollups configures the worker to use the workspace calendar
// and ledger. recoverDaily attempts authorized daily recovery and lists remaining
// pending days. The worker serializes publication of daily, weekly and monthly notes.
func (w *Worker) activateWorkspaceRollups(ctx context.Context, store *sqlite.Store, zone string, now time.Time, recoverDaily func(context.Context) ([]string, error)) error {
	if recoverDaily == nil {
		return errors.New("workspace rollups require daily recovery")
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return err
	}
	settings, err := store.ActivateRollups(ctx, now.In(location).Format(time.DateOnly), zone)
	if err != nil {
		return err
	}
	location, err = time.LoadLocation(settings.Zone)
	if err != nil {
		return err
	}
	firstDay, err := time.ParseInLocation(time.DateOnly, settings.FirstDay, location)
	if err != nil {
		return err
	}
	w.loc, w.firstDay, w.firstWeek = location, firstDay, monday(firstDay)
	w.workspaceRollups = &workspaceRollups{store: store, recoverDaily: recoverDaily}
	return nil
}

func (w *Worker) workspaceRollup(ctx context.Context, kind, source, target string) error {
	key := "day_to_week"
	date, valid := dayFromName(source, w.loc)
	if kind == "month" {
		key = "week_to_month"
		date, valid = weekFromName(source, w.loc)
	}
	if !valid {
		return errors.New("invalid_workspace_rollup_source")
	}
	store := w.workspaceRollups.store
	day := date.Format(time.DateOnly)
	outcome, err := store.RollupResult(ctx, key, day)
	if err != nil {
		return errors.New("read_period_checkpoint")
	}
	if outcome != "" {
		return nil
	}
	files, err := w.openPeriods(false)
	if err != nil {
		return stage("open_period_directory", err)
	}
	if files == nil {
		return errors.New("missing_period_directory")
	}
	defer files.Close()
	body, file, err := openWorkspaceMarkdown(files, target)
	if err != nil {
		return stage("read_period_target", err)
	}
	if file != nil {
		defer file.Close()
	}
	marker := kind + " " + source
	committed, err := workspaceMarker(body, marker)
	if err != nil {
		return stage("read_period_target", err)
	}
	if committed {
		if err := syncMemoryFile(files, file); err != nil {
			return errors.New("sync_period_target")
		}
		outcome = "appended"
	} else {
		if len(body) > requestBudget {
			return errTooLarge
		}
		notes, err := readText(files, source, requestBudget)
		if err != nil {
			return stage("read_period_source", err)
		}
		var addition string
		if strings.TrimSpace(notes) != "" {
			addition, err = w.request(ctx, kind, rollupInput{Source: source, Target: target, NewNotes: notes, Existing: string(body)})
			if err != nil {
				return err
			}
		}
		outcome = "no_change"
		if addition != "" {
			if err := publishWorkspaceBlock(files, target, marker, string(body), addition); err != nil {
				return errors.New("append_period")
			}
			outcome = "appended"
		}
	}
	if err := store.CompleteRollup(ctx, key, day, outcome); err != nil {
		return errors.New("save_period_checkpoint")
	}
	return nil
}
