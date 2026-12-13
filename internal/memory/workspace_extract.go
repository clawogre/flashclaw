package memory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite"
)

// ExtractWorkspaceEpoch processes one authorized memory job. A channel that
// includes native images supplies an image summarizer bound to this scope.
func (w *Worker) ExtractWorkspaceEpoch(ctx context.Context, store *sqlite.Store, scope sqlite.Scope, id int64, day time.Time,
	summarizeImages func(context.Context, string, []string) (string, error)) (result error) {
	dayKey := day.In(w.loc).Format(time.DateOnly)
	stage := "read_epoch"
	var cause error
	defer func() {
		if result != nil {
			// Model and history failures already carry bounded diagnostic reasons.
			// Other step errors are recorded at their checkpoint/publication site.
			fields := []zap.Field{zap.String("day", dayKey)}
			if stage == "summarize" || stage == "read_turns" {
				fields = memoryFailureDetails(result, append(fields, zap.Error(result))...)
			} else if cause != nil {
				fields = append(fields, zap.Error(cause))
			}
			workspaceDailyLog(ctx, scope, id, "extract", "finish", "failed", append(fields, zap.String("failed_step", stage))...)
		}
	}()
	epoch, err := store.Epoch(ctx, scope, id)
	if err != nil {
		cause = err
		return errors.New("read_workspace_epoch")
	}
	if epoch.PendingDay != nil {
		stage = "recover_pending"
		files, err := w.openPeriods(false)
		if err != nil {
			cause = err
			return errors.New("open_workspace_memory")
		}
		if files != nil {
			defer files.Close()
		}
		if err := RecoverWorkspaceDaily(ctx, files, store, scope, epoch); err != nil {
			return errors.New("recover_workspace_daily")
		}
		stage = "reload_epoch"
		epoch, err = store.Epoch(ctx, scope, id)
		if err != nil {
			cause = err
			return errors.New("reload_workspace_epoch")
		}
	}
	fields := workspaceDailyFields(dayKey, epoch, epoch.StableThrough)
	if epoch.StableThrough == epoch.MemorizedThrough {
		workspaceDailyLog(ctx, scope, id, "extract", "select_range", "already_current", fields...)
		return nil
	}
	fields = append(fields, zap.Int64("base_through", epoch.BaseThrough), zap.Bool("using_prior_summary", epoch.MemorySafe && epoch.Summary != ""))
	workspaceDailyLog(ctx, scope, id, "extract", "select_range", "selected", fields...)
	stage = "read_turns"
	input := dailyInput{}
	if epoch.MemorySafe {
		input.PreviousSummary = epoch.Summary
	}
	var images []string
	newContent := false
	excluded := 0
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for after := epoch.BaseThrough; after < epoch.StableThrough; {
		page, err := store.History(read, scope, after, epoch.StableThrough, pageSize)
		if err != nil || len(page) == 0 {
			return newEpochPageError(err, after, epoch.StableThrough)
		}
		for _, row := range page {
			after = row.ID
			if row.MemoryExcluded {
				excluded++
				continue
			}
			turn := workspaceMemoryTurn(row, epoch, summarizeImages != nil)
			input.Turns = append(input.Turns, turn)
			images = append(images, turn.ImageIDs...)
			images = append(images, turn.RetrievedImageIDs...)
			newContent = newContent || turn.New
		}
	}
	cancel()
	fields = append(fields, zap.Int("included_turns", len(input.Turns)), zap.Int("excluded_turns", excluded), zap.Int("image_references", len(images)))
	workspaceDailyLog(ctx, scope, id, "extract", "select_turns", "completed", fields...)
	if !newContent {
		workspaceDailyLog(ctx, scope, id, "extract", "summarize", "skipped_no_new_eligible_turns", fields...)
		stage = "checkpoint"
		return memorizeWorkspaceNoChange(ctx, store, scope, epoch, dayKey, "no_new_eligible_turns")
	}
	stage = "read_daily_markdown"
	files, err := w.openPeriods(false)
	if err != nil {
		cause = err
		return errors.New("open_workspace_memory")
	}
	var daily string
	if files != nil {
		defer files.Close()
		daily, err = readText(files, dayKey+".md")
		if err != nil {
			cause = err
			return errors.New("read_workspace_daily")
		}
	}
	input.ExistingDaily = daily
	stage = "summarize"
	workspaceDailyLog(ctx, scope, id, "extract", stage, "started", fields...)
	addition, err := w.requestWithImages(ctx, "day", input, summarizeImages, images...)
	if err != nil {
		return err
	}
	if addition == "" {
		workspaceDailyLog(ctx, scope, id, "extract", stage, "no_change", fields...)
		stage = "checkpoint"
		return memorizeWorkspaceNoChange(ctx, store, scope, epoch, dayKey, "model_no_change")
	}
	workspaceDailyLog(ctx, scope, id, "extract", stage, "addition_ready", fields...)
	stage = "open_publication_directory"
	target, err := w.openPeriods(true)
	if err != nil {
		cause = err
		return errors.New("open_workspace_memory_for_write")
	}
	defer target.Close()
	stage = "publication_or_checkpoint"
	return PublishWorkspaceDaily(ctx, target, store, scope, epoch, dayKey, daily, addition)
}

func workspaceMemoryTurn(row sqlite.Turn, epoch sqlite.Epoch, withImages bool) memoryTurn {
	turn := memoryTurn{
		ID: row.ID, Unfinished: row.State == "unfinished",
		New: row.ID > epoch.MemorizedThrough,
	}
	if row.FinalText != nil {
		turn.Assistant = *row.FinalText
	}
	var inputs, references []string
	for _, step := range row.Steps {
		switch step.Kind {
		case "input":
			inputs = append(inputs, step.Body)
			var metadata struct {
				ReplyTarget string `json:"reply_target"`
			}
			if len(step.Metadata) != 0 && json.Unmarshal(step.Metadata, &metadata) == nil && metadata.ReplyTarget != "" {
				references = append(references, metadata.ReplyTarget)
			}
			if withImages {
				turn.ImageIDs = append(turn.ImageIDs, step.ImageIDs...)
			}
		case "tool_round":
			if withImages {
				for _, call := range step.Calls {
					turn.RetrievedImageIDs = append(turn.RetrievedImageIDs, call.ImageIDs...)
				}
			}
		}
	}
	turn.User = strings.Join(inputs, "\n\n")
	turn.ReplyTarget = strings.Join(references, "\n\n")
	return turn
}
