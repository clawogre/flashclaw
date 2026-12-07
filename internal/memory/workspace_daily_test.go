package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite/single"
)

func TestWorkspaceDailyRecoveryUsesExactDayAndVersion(t *testing.T) {
	for _, phase := range []string{"prepared", "published", "damaged", "unprepared", "other epoch", "other version", "embedded marker", "invalid UTF-8"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			var seen dailyInput
			worker, err := Open(dir, "", func(_ context.Context, kind, payload string) (string, error) {
				require.Equal(t, "day", kind)
				require.NoError(t, json.Unmarshal([]byte(payload), &seen))
				return "new daily addition", nil
			}, zap.NewNop())
			require.NoError(t, err)
			defer worker.Close()
			worker.loc = time.UTC
			files := worker.files
			path := filepath.Join(dir, single.Filename)
			store, err := single.Open(ctx, path)
			require.NoError(t, err)
			key := single.Identity{Channel: "feishu", Connector: "app", Principal: "owner", ChatKind: "private", Chat: "chat", Thread: "root"}
			scope, err := store.Resolve(ctx, key, nil, func(_ context.Context, _ single.Identity) error { return nil })
			require.NoError(t, err)
			before := time.Date(2026, 12, 7, 23, 59, 0, 0, time.UTC)
			first, err := store.StartTurn(ctx, scope, single.Input{Body: "first turn"}, false, before)
			require.NoError(t, err)
			require.NoError(t, store.FinishTurn(ctx, scope, first, "silent", nil, before))
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			if phase != "unprepared" {
				require.NoError(t, store.PrepareDaily(ctx, scope, epoch.ID, 0, first, "2026-12-07"))
			}
			marker := workspaceDailyMarker(epoch.ID, first)
			switch phase {
			case "published":
				require.NoError(t, publishWorkspaceBlock(files, "2026-12-07.md", marker, "", "saved"))
			case "unprepared":
				require.NoError(t, publishWorkspaceBlock(files, "2026-12-07.md", marker, "", "unprepared marker"))
			case "other epoch":
				require.NoError(t, publishWorkspaceBlock(files, "2026-12-07.md", workspaceDailyMarker(epoch.ID+1, first), "", "unrelated note"))
			case "other version":
				require.NoError(t, publishWorkspaceBlock(files, "2026-12-07.md", workspaceDailyMarker(epoch.ID, first*10), "", "different version"))
			case "damaged":
				require.NoError(t, files.WriteFile("2026-12-07.md", []byte("saved\n"+markerLine(marker)), 0600))
			case "embedded marker":
				body := strings.Repeat("x", requestBudget+1) + markerLine(marker) + "\n"
				require.NoError(t, files.WriteFile("2026-12-07.md", []byte(body), 0600))
			case "invalid UTF-8":
				require.NoError(t, files.WriteFile("2026-12-07.md", []byte{0xe4, 0xb8}, 0600))
			}
			otherDay := "other text\n" + markerLine(marker) + "\n"
			require.NoError(t, files.WriteFile("2026-12-08.md", []byte(otherDay), 0600))
			after := before.Add(2 * time.Minute)
			next, err := store.StartTurn(ctx, scope, single.Input{Body: "next turn"}, false, after)
			require.NoError(t, err)
			require.NoError(t, store.FinishTurn(ctx, scope, next, "silent", nil, after))
			require.NoError(t, store.Close())

			store, err = single.Open(ctx, path)
			require.NoError(t, err)
			defer store.Close()
			scope, err = store.Lookup(ctx, key, func(_ context.Context, _ single.Identity) error { return nil })
			require.NoError(t, err)
			epoch, err = store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			blocked := phase == "damaged" || phase == "embedded marker" || phase == "invalid UTF-8"
			err = RecoverWorkspaceDaily(ctx, files, store, scope, epoch)
			if blocked {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			epoch, err = store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			assert.Equal(t, next, epoch.StableThrough)
			if phase == "published" {
				assert.Equal(t, first, epoch.MemorizedThrough)
			} else {
				assert.Zero(t, epoch.MemorizedThrough)
			}
			if blocked {
				require.NotNil(t, epoch.PendingThrough)
				assert.Equal(t, first, *epoch.PendingThrough)
			} else {
				assert.Nil(t, epoch.PendingThrough)
			}
			beforeNote, readErr := files.ReadFile("2026-12-07.md")
			err = worker.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, after, nil)
			if blocked {
				require.Error(t, err)
				require.Empty(t, seen.Turns)
				return
			}
			require.NoError(t, err)
			require.Equal(t, otherDay, seen.ExistingDaily)
			require.Equal(t, []memoryTurn{
				{ID: first, User: "first turn", New: phase != "published"},
				{ID: next, User: "next turn", New: true},
			}, seen.Turns)
			prior, err := files.ReadFile("2026-12-07.md")
			require.Equal(t, readErr == nil, err == nil)
			require.Equal(t, beforeNote, prior)
			newer, err := files.ReadFile("2026-12-08.md")
			require.NoError(t, err)
			require.Contains(t, string(newer), "new daily addition\n"+markerLine(workspaceDailyMarker(epoch.ID, next)))
			epoch, err = store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.Equal(t, next, epoch.MemorizedThrough)
		})
	}
}
