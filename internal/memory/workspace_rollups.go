package memory

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"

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
	return w.workspaceRollupWithSync(ctx, kind, source, target, syncDir)
}

func (w *Worker) workspaceRollupWithSync(ctx context.Context, kind, source, target string, syncDirectory func(*os.Root) error) (retErr error) {
	log := w.log.With(zap.String("rollup_kind", kind), zap.String("source", source), zap.String("target", target))
	defer func() {
		if retErr != nil {
			log.Debug("memory rollup", memoryFailureFields(retErr, zap.String("stage_status", "failed"))...)
		}
	}()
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
		log.Debug("memory rollup", zap.String("stage", "checkpoint"), zap.String("outcome", "already_complete"), zap.String("checkpoint_result", outcome))
		return nil
	}
	log.Debug("memory rollup", zap.String("stage", "checkpoint"), zap.String("outcome", "pending"))
	files, err := w.openPeriods(false)
	if err != nil {
		return errors.New("open_period_directory")
	}
	if files == nil {
		return errors.New("missing_period_directory")
	}
	defer files.Close()
	body, file, err := openWorkspaceMarkdown(files, target)
	if err != nil {
		return errors.New("read_period_target")
	}
	if file != nil {
		defer file.Close()
	}
	marker := kind + " " + source
	committed, err := workspaceMarker(body, marker)
	if err != nil {
		return errors.New("read_period_target")
	}
	if committed {
		if err := syncMemoryFile(files, file); err != nil {
			return errors.New("sync_period_target")
		}
		outcome = "appended"
		log.Debug("memory rollup", zap.String("stage", "publication"), zap.String("outcome", "reused_existing_marker"))
	} else {
		notes, err := readText(files, source)
		if err != nil {
			return errors.New("read_period_source")
		}
		var addition string
		if strings.TrimSpace(notes) != "" {
			log.Debug("memory rollup", zap.String("stage", "summarize"), zap.String("outcome", "started"))
			addition, err = w.request(ctx, kind, rollupInput{Source: source, Target: target, NewNotes: notes, Existing: string(body)})
			if err != nil {
				return err
			}
		} else {
			log.Debug("memory rollup", zap.String("stage", "summarize"), zap.String("outcome", "skipped"), zap.String("reason", "empty_or_missing_source"))
		}
		outcome = "no_change"
		if addition != "" {
			visible, err := writeWorkspaceBlock(files, target, marker, string(body), addition, syncDirectory)
			if err != nil {
				outcome, reason := "not_published", "write_failed"
				switch {
				case visible:
					outcome, reason = "durability_unconfirmed", "directory_sync_failed"
				case errors.Is(err, errWorkspaceMarkdownChanged), errors.Is(err, errWorkspaceMarkdownReplaced):
					reason = "target_changed"
				case errors.Is(err, errWorkspaceTempWrite):
					reason = "temporary_file_write_failed"
				}
				fields := []zap.Field{zap.String("stage", "publication"), zap.String("outcome", outcome), zap.String("reason", reason)}
				// An OS error may embed paths; retain only the system error code.
				if code, ok := errors.AsType[syscall.Errno](err); ok {
					fields = append(fields, zap.Uint64("errno", uint64(code)))
				}
				log.Debug("memory rollup", fields...)
				return errors.New("append_period")
			}
			outcome = "appended"
		}
		log.Debug("memory rollup", zap.String("stage", "publication"), zap.String("outcome", outcome))
	}
	if err := store.CompleteRollup(ctx, key, day, outcome); err != nil {
		return errors.New("save_period_checkpoint")
	}
	log.Debug("memory rollup", zap.String("stage", "checkpoint"), zap.String("outcome", "advanced"),
		zap.String("previous_result", ""), zap.String("checkpoint_result", outcome))
	return nil
}
