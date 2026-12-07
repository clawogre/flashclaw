package sqlite

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestRestartRecoveryStorage(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "upgrade from version 2"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), Filename)
			if upgrade {
				prior := fstest.MapFS{}
				for _, name := range []string{"migrations/00001_workspace.sql", "migrations/00002_session_id.sql"} {
					migration, err := workspaceMigrations.ReadFile(name)
					require.NoError(t, err)
					prior[name] = &fstest.MapFile{Data: migration}
				}
				writer, _, err := openWriter(path, true)
				require.NoError(t, err)
				require.NoError(t, prepareSchema(ctx, writer, prior, true, false))
				_, err = writer.ExecContext(ctx, `INSERT INTO channel_chats
					(channel,connector_key,principal_key,external_chat_key,chat_kind,display_name)
					VALUES ('telegram','bot:1','2','-3','group','preserved group')`)
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				_, err = OpenExisting(ctx, path)
				require.ErrorContains(t, err, "run migrate-storage")
				require.NoError(t, MigrateExisting(ctx, path))
			} else {
				require.NoError(t, CreateFresh(ctx, path))
			}
			store, err := OpenExisting(ctx, path)
			require.NoError(t, err)
			if upgrade {
				var title string
				require.NoError(t, store.db.QueryRowContext(ctx, `SELECT display_name FROM channel_chats WHERE external_chat_key='-3'`).Scan(&title))
				assert.Equal(t, "preserved group", title)
			}
			identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
			denied := identity
			denied.Thread = "topic:5"
			authorize := func(_ context.Context, candidate Identity) error {
				if candidate != identity {
					return ErrNotFound
				}
				return nil
			}
			channels := NewChannels(store, MediaRoots{})
			wanted := conversation.RecoveryProgress{MessageID: "23", Text: "shutdown progress"}
			marker := channels.RestartRecovery(identity, authorize)
			require.NoError(t, marker.Save(ctx, conversation.RecoveryProgress{}))
			require.NoError(t, marker.RecordProgress(ctx, wanted))
			require.NoError(t, channels.RestartRecovery(identity, authorize).Save(ctx, conversation.RecoveryProgress{}))
			require.NoError(t, channels.RestartRecovery(denied, func(context.Context, Identity) error { return nil }).Save(ctx, wanted))
			require.NoError(t, store.Close())

			store, err = OpenExisting(ctx, path)
			require.NoError(t, err)
			defer store.Close()
			channels = NewChannels(store, MediaRoots{})
			candidates, err := channels.RestartCandidates(ctx, identity, authorize)
			require.NoError(t, err)
			assert.Equal(t, []Identity{identity}, candidates)
			_, claimed, err := channels.RestartRecovery(denied, authorize).Claim(ctx)
			require.ErrorIs(t, err, ErrNotFound)
			assert.False(t, claimed)

			results := make(chan conversation.RecoveryProgress, 2)
			var claimers sync.WaitGroup
			for range 2 {
				claimers.Go(func() {
					progress, claimed, err := channels.RestartRecovery(identity, authorize).Claim(ctx)
					assert.NoError(t, err)
					if claimed {
						results <- progress
					}
				})
			}
			claimers.Wait()
			close(results)
			require.Len(t, results, 1)
			assert.Equal(t, wanted, <-results)
			require.NoError(t, channels.RestartRecovery(identity, authorize).RecordProgress(ctx, wanted))
			candidates, err = channels.RestartCandidates(ctx, identity, authorize)
			require.NoError(t, err)
			assert.Empty(t, candidates)
		})
	}
}
