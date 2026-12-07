package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/storage/sqlite/single"
)

func TestWorkspaceDailyRecoveryUsesExactDayAndVersion(t *testing.T) {
	for _, phase := range []string{"prepared", "published", "damaged", "unprepared"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			files, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer files.Close()
			path := filepath.Join(dir, single.Filename)
			store, err := single.Open(ctx, path)
			require.NoError(t, err)
			key := single.Identity{Channel: "feishu", Connector: "app", Principal: "owner", ChatKind: "private", Chat: "chat", Thread: "root"}
			scope, err := store.Resolve(ctx, key, nil, func(_ context.Context, _ single.Identity) error { return nil })
			require.NoError(t, err)
			before := time.Date(2026, 12, 7, 23, 59, 0, 0, time.UTC)
			first, err := store.StartTurn(ctx, scope, single.Input{}, false, before)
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
			case "damaged":
				require.NoError(t, files.WriteFile("2026-12-07.md", []byte("saved\n"+markerLine(marker)), 0600))
			}
			require.NoError(t, files.WriteFile("2026-12-08.md", []byte("other text\n"+markerLine(marker)+"\n"), 0600))
			after := before.Add(2 * time.Minute)
			next, err := store.StartTurn(ctx, scope, single.Input{}, false, after)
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
			err = RecoverWorkspaceDaily(ctx, files, store, scope, epoch)
			if phase == "damaged" {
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
			if phase == "damaged" {
				require.NotNil(t, epoch.PendingThrough)
				assert.Equal(t, first, *epoch.PendingThrough)
			} else {
				assert.Nil(t, epoch.PendingThrough)
			}
		})
	}
}
