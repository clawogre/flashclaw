package sqlite

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
)

func TestRestartRecoveryStorage(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		name := "fresh"
		if upgrade {
			name = "upgrade from version 5"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), Filename)
			if upgrade {
				prior := fstest.MapFS{}
				for _, name := range []string{
					"migrations/00001_workspace.sql", "migrations/00002_session_id.sql",
					"migrations/00003_restart_recovery.sql", "migrations/00004_inbound_file_ref.sql",
					"migrations/00005_ticker_command.sql",
				} {
					migration, err := workspaceMigrations.ReadFile(name)
					require.NoError(t, err)
					prior[name] = &fstest.MapFile{Data: migration}
				}
				writer, _, err := openWriter(path, true)
				require.NoError(t, err)
				require.NoError(t, prepareSchema(ctx, writer, prior, path, true))
				_, err = writer.ExecContext(ctx, `INSERT INTO channel_chats
					(channel,connector_key,principal_key,external_chat_key,chat_kind,display_name)
					VALUES ('telegram','bot:1','2','-3','group','preserved group')`)
				require.NoError(t, err)
				_, err = writer.ExecContext(ctx, `INSERT INTO conversations (chat_id,external_thread_key)
					SELECT id,'topic:4' FROM channel_chats WHERE external_chat_key='-3'`)
				require.NoError(t, err)
				_, err = writer.ExecContext(ctx, `INSERT INTO restart_recovery (conversation_id,message_id,displayed_text)
					SELECT id,'23','shutdown progress' FROM conversations WHERE external_thread_key='topic:4'`)
				require.NoError(t, err)
				require.NoError(t, writer.Close())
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
			if !upgrade {
				require.NoError(t, marker.Save(ctx, conversation.RecoveryProgress{}))
				require.NoError(t, marker.RecordProgress(ctx, wanted))
			}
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

func TestRestartOriginIsScopedAndInvalidatedByReset(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	require.NoError(t, CreateFresh(ctx, path))
	store, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	defer func() { assert.NoError(t, store.Close()) }()
	identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
	other := identity
	other.Thread = "topic:5"
	authorize := func(context.Context, Identity) error { return nil }
	origin, err := store.Resolve(ctx, identity, nil, authorize)
	require.NoError(t, err)
	otherScope, err := store.Resolve(ctx, other, nil, authorize)
	require.NoError(t, err)
	rowID, err := store.StartTurn(ctx, origin, Input{Body: "make fixture result"}, false, time.Now())
	require.NoError(t, err)
	otherRowID, err := store.StartTurn(ctx, otherScope, Input{Body: "separate fixture"}, false, time.Now())
	require.NoError(t, err)
	marker := NewChannels(store, MediaRoots{}).RestartRecovery(identity, authorize)
	// Simulate a first restart, then a compaction during that resumed work.
	// The second interruption still refers to the original turn, not the
	// current epoch's ownership boundary.
	require.NoError(t, marker.Save(ctx, conversation.RecoveryProgress{InterruptedTurnRowID: rowID}))
	first, claimed, err := marker.Claim(ctx)
	require.NoError(t, err)
	require.True(t, claimed)
	require.Equal(t, rowID, first.InterruptedTurnRowID)
	require.NoError(t, store.FinishTurn(ctx, origin, rowID, "unfinished", nil, time.Now()))
	epoch, err := store.ActiveEpoch(ctx, origin)
	require.NoError(t, err)
	require.NoError(t, store.Compact(ctx, origin, epoch.ID, epoch.StableThrough, rowID, "fixture summary", false, time.Now()))
	active, err := store.ActiveEpoch(ctx, origin)
	require.NoError(t, err)
	require.Equal(t, rowID, active.OwnedAfter)
	for _, tc := range []struct {
		name      string
		row, want int64
		reset     bool
	}{
		{name: "other topic", row: otherRowID},
		{name: "original topic", row: rowID, want: rowID},
		{name: "reset after save", row: rowID, reset: true},
		{name: "reset before save", row: rowID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, marker.Save(ctx, conversation.RecoveryProgress{InterruptedTurnRowID: tc.row}))
			// Recording a platform acknowledgement must not replace task provenance.
			receipt := conversation.RecoveryProgress{MessageID: "71", Text: "fixture notice"}
			require.NoError(t, marker.RecordProgress(ctx, receipt))
			if tc.reset {
				require.NoError(t, store.Reset(ctx, origin, time.Now()))
			}
			got, claimed, err := marker.Claim(ctx)
			require.NoError(t, err)
			require.True(t, claimed)
			receipt.InterruptedTurnRowID = tc.want
			assert.Equal(t, receipt, got)
		})
	}
}

func TestRestartRecoveryFollowsOnlyUnambiguousClaimedShellOrigins(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		origins                  []int
		ordinary, reset, follows bool
	}{
		{name: "one job", origins: []int{0}, follows: true},
		{name: "two jobs for one task", origins: []int{0, 0}, follows: true},
		{name: "two different tasks", origins: []int{0, 1}},
		{name: "unattributed old job", origins: []int{0, -1}},
		{name: "event consumed in ordinary turn", origins: []int{0}, ordinary: true},
		{name: "reset before restarting", origins: []int{0}, reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, path := fixtureStore(t)
			identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
			scope, err := store.Resolve(ctx, identity, nil, allowFixture)
			require.NoError(t, err)
			var original [2]int64
			completeJob := func(origin int64) {
				t.Helper()
				id := generatedid.New(generatedid.Job)
				require.NoError(t, store.startJob(ctx, scope, 0, id, "fixture", origin))
				require.NoError(t, store.FinishJob(ctx, scope, 0, conversation.ShellJob{ID: id, State: conversation.ShellExited, ExitCode: new(0)}))
			}
			for i := range original {
				original[i], err = store.StartTurn(ctx, scope, Input{Body: "make fixture result"}, false, time.Now())
				require.NoError(t, err)
				for _, task := range tc.origins {
					if task == i {
						completeJob(original[i])
					}
				}
				require.NoError(t, store.FinishTurn(ctx, scope, original[i], "unfinished", nil, time.Now()))
			}
			for _, task := range tc.origins {
				if task < 0 {
					completeJob(0)
				}
			}
			target := EventTarget{Now: time.Now()}
			if tc.ordinary {
				target.TurnID, err = store.StartTurn(ctx, scope, Input{Body: "new ordinary input"}, false, time.Now())
				require.NoError(t, err)
			}
			interrupted, events, err := store.ClaimJobExits(ctx, scope, target, len(tc.origins))
			require.NoError(t, err)
			require.Len(t, events, len(tc.origins))
			require.Positive(t, interrupted)
			marker := NewChannels(store, MediaRoots{}).RestartRecovery(identity, allowFixture)
			require.NoError(t, marker.Save(ctx, conversation.RecoveryProgress{InterruptedTurnRowID: interrupted}))
			if tc.reset {
				require.NoError(t, store.Reset(ctx, scope, time.Now()))
			}
			reopened, err := OpenExisting(ctx, path)
			require.NoError(t, err)
			defer func() { assert.NoError(t, reopened.Close()) }()
			progress, claimed, err := NewChannels(reopened, MediaRoots{}).RestartRecovery(identity, allowFixture).Claim(ctx)
			require.NoError(t, err)
			require.True(t, claimed)
			want := interrupted
			if tc.follows {
				want = original[0]
			} else if tc.reset {
				want = 0
			}
			assert.Equal(t, want, progress.InterruptedTurnRowID)
		})
	}
}
