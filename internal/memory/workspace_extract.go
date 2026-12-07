package memory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"flashclaw/internal/storage/sqlite/single"
)

// ExtractWorkspaceEpoch processes one authorized memory job. A channel that
// includes native images supplies an image summarizer bound to this scope.
func (w *Worker) ExtractWorkspaceEpoch(ctx context.Context, store *single.Store, scope single.Scope, id int64, day time.Time,
	summarizeImages func(context.Context, string, []string) (string, error)) error {
	epoch, err := store.Epoch(ctx, scope, id)
	if err != nil {
		return errors.New("read_workspace_epoch")
	}
	if epoch.PendingDay != nil {
		if err := RecoverWorkspaceDaily(ctx, w.files, store, scope, epoch); err != nil {
			return stage("recover_workspace_daily", err)
		}
		epoch, err = store.Epoch(ctx, scope, id)
		if err != nil {
			return errors.New("reload_workspace_epoch")
		}
	}
	if epoch.StableThrough == epoch.MemorizedThrough {
		return nil
	}
	input := dailyInput{}
	if epoch.MemorySafe {
		input.PreviousSummary = epoch.Summary
	}
	var images []string
	newContent := false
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
	dayKey := day.In(w.loc).Format(time.DateOnly)
	if !newContent {
		return PublishWorkspaceDaily(ctx, w.files, store, scope, epoch, dayKey, "", "")
	}
	daily, err := readText(w.files, dayKey+".md", unlimitedMemoryRead)
	if err != nil {
		return stage("read_workspace_daily", err)
	}
	input.ExistingDaily = daily
	addition, err := w.requestWithImages(ctx, "day", input, summarizeImages, images...)
	if err != nil {
		return err
	}
	return PublishWorkspaceDaily(ctx, w.files, store, scope, epoch, dayKey, daily, addition)
}

func workspaceMemoryTurn(row single.Turn, epoch single.Epoch, withImages bool) memoryTurn {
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
