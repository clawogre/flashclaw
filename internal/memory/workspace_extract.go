package memory

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
)

// ExtractWorkspaceEpoch processes one authorized memory job. A channel that
// includes native images supplies an image summarizer bound to this scope.
func (w *Worker) ExtractWorkspaceEpoch(ctx context.Context, store *sqlite.Store, scope sqlite.Scope, id int64, day time.Time,
	summarizeImages func(context.Context, string, []string) (string, error)) (result error) {
	day = day.In(w.loc)
	dayKey := day.Format(time.DateOnly)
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
		// Retired local-file preparations are not publication proof in Viking.
		// Discard only the old intent; never advance its epoch or migrate its file.
		if epoch.PendingThrough == nil {
			return errors.New("invalid epoch checkpoint")
		}
		if err := store.ClearDaily(ctx, scope, id, *epoch.PendingThrough, *epoch.PendingDay); err != nil {
			return err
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
		return advanceWorkspaceMemory(ctx, store, scope, epoch, dayKey, "no_new_eligible_turns")
	}
	stage = "read_viking_entries"
	input.ExistingDaily, err = w.entries.Existing(ctx, day)
	if err != nil {
		cause = err
		return errors.New("read_viking_entries")
	}
	stage = "summarize"
	workspaceDailyLog(ctx, scope, id, "extract", stage, "started", fields...)
	entries, err := w.requestWithImages(ctx, "day", input, summarizeImages, images...)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		workspaceDailyLog(ctx, scope, id, "extract", stage, "no_change", fields...)
		stage = "checkpoint"
		return advanceWorkspaceMemory(ctx, store, scope, epoch, dayKey, "model_no_change")
	}
	workspaceDailyLog(ctx, scope, id, "extract", stage, "addition_ready", fields...)
	stage = "publish_entries"
	ctx = servicelog.WithFields(ctx, zap.String("import_batch_id", generatedid.New(generatedid.ImportBatch)))
	importCtx := servicelog.WithFields(ctx, zap.Int64("conversation_id", scope.ID()), zap.Int64("epoch_id", id))
	if err := publishEntries(importCtx, w.entries, day, entries, func(uri string) {
		workspaceDailyLog(ctx, scope, id, "extract", "publish_entry", "stored", append(workspaceDailyFields(dayKey, epoch, epoch.StableThrough), zap.String("uri", uri))...)
	}); err != nil {
		cause = err
		return err
	}
	stage = "checkpoint"
	return advanceWorkspaceMemory(ctx, store, scope, epoch, dayKey, "all_entries_stored")
}

func workspaceMemoryTurn(row sqlite.Turn, epoch sqlite.Epoch, withImages bool) memoryTurn {
	turn := memoryTurn{
		ID: row.ID, Unfinished: row.State == "unfinished",
		New: row.ID > epoch.MemorizedThrough,
	}
	if row.FinalText != nil {
		turn.Assistant = *row.FinalText
	}
	// Preserve the order between user follow-ups and tool rounds. Keep the
	// compact representation for turns that have no tool history.
	withTools := slices.ContainsFunc(row.Steps, func(step sqlite.Step) bool { return step.Kind == "tool_round" })
	var inputs, references []string
	for _, step := range row.Steps {
		switch step.Kind {
		case "input":
			var metadata struct {
				ReplyTarget string `json:"reply_target"`
			}
			if len(step.Metadata) != 0 && json.Unmarshal(step.Metadata, &metadata) != nil {
				metadata.ReplyTarget = ""
			}
			entry := memoryStep{Kind: step.Kind, Text: step.Body, ReplyTarget: metadata.ReplyTarget}
			if withImages {
				entry.ImageIDs = step.ImageIDs
				turn.ImageIDs = append(turn.ImageIDs, step.ImageIDs...)
			}
			if withTools {
				turn.Steps = append(turn.Steps, entry)
			} else {
				inputs = append(inputs, step.Body)
				if metadata.ReplyTarget != "" {
					references = append(references, metadata.ReplyTarget)
				}
			}
		case "tool_round":
			entry := memoryStep{Kind: step.Kind, Text: step.Body}
			for _, call := range step.Calls {
				item := memoryToolCall{Name: call.Name, Arguments: call.Arguments, Result: call.Result}
				if withImages {
					item.ImageIDs = call.ImageIDs
					turn.RetrievedImageIDs = append(turn.RetrievedImageIDs, call.ImageIDs...)
				}
				entry.Calls = append(entry.Calls, item)
			}
			turn.Steps = append(turn.Steps, entry)
		}
	}
	turn.User = strings.Join(inputs, "\n\n")
	turn.ReplyTarget = strings.Join(references, "\n\n")
	return turn
}
