package feishu

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/memory"
	"flashclaw/internal/storage/sqlite"
)

func TestMappedMemoryRecoveryPauseAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	cfg := fixtureConfig
	logger := zap.NewNop()
	open := func() *sqlite.Store {
		t.Helper()
		store, err := sqlite.Open(ctx, path)
		require.NoError(t, err)
		return store
	}
	writer := open()
	writer.EnableFeishuEpochs()
	history := NewHistory(writer, cfg, logger)
	scope := scopeFor(cfg, incoming{chat: "oc_private"})
	key, err := writer.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	leave := history.enter(key)
	id, err := writer.BeginTurn(ctx, key, "live input")
	require.NoError(t, err)
	reader, err := sqlite.OpenEpochReader(ctx, path)
	require.NoError(t, err)
	for range history.Pending(reader)(ctx, 8) {
		t.Error("recovered a live turn")
	}
	require.NoError(t, writer.AddTurnInputs(ctx, key, id, "saved before interruption"))
	leave()
	require.NoError(t, reader.Close())
	require.NoError(t, writer.Close())

	writer = open()
	paused, err := writer.BeginImageTurn(ctx, key, "", "", []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png"})
	require.NoError(t, err)
	require.NoError(t, writer.FinishTurn(ctx, key, paused, "history-only vision reply"))
	require.NoError(t, writer.Close())

	writer = open()
	defer writer.Close()
	writer.EnableFeishuEpochs()
	history = NewHistory(writer, cfg, logger)
	reader, err = sqlite.OpenEpochReader(ctx, path)
	require.NoError(t, err)
	defer reader.Close()
	resumed, err := writer.BeginTurnWithReplyTarget(ctx, key, "resumed input", "first item")
	require.NoError(t, err)
	require.NoError(t, writer.FinishTurn(ctx, key, resumed, "resumed reply"))
	job := nextJob(t, history, reader)
	first, err := job.Source.Epoch(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, id, first.CurrentVersion)
	turns, err := job.Source.EpochTurns(ctx, first, 0, 8)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	require.Equal(t, "live input\n\nsaved before interruption", turns[0].User)
	require.True(t, turns[0].Unfinished())
	require.NoError(t, job.RecordDailyCommit(ctx, job.ID, "2026-12-05"))
	require.NoError(t, job.Advance(ctx, job.ID, first.CurrentVersion))
	day, err := job.DailyCommit(ctx, job.ID)
	require.NoError(t, err)
	require.Empty(t, day)

	next := nextJob(t, history, reader)
	require.True(t, job.Feishu)
	require.True(t, next.Feishu)
	require.NotEqual(t, job.ID, next.ID)
	epoch, err := next.Source.Epoch(ctx, next.ID)
	require.NoError(t, err)
	require.Equal(t, paused, epoch.OwnedAfterID)
	require.Equal(t, resumed, epoch.CurrentVersion)
	turns, err = next.Source.EpochTurns(ctx, epoch, 0, 8)
	require.NoError(t, err)
	require.Len(t, turns, 2)
	require.Equal(t, id, turns[0].ID, "eligible history remains as context")
	require.Equal(t, resumed, turns[1].ID)
	require.Equal(t, "first item", turns[1].MemoryReplyTarget)
}

func nextJob(t *testing.T, source *History, reader *sqlite.Store) memory.EpochJob {
	t.Helper()
	for job := range source.Pending(reader)(t.Context(), 8) {
		return job
	}
	t.Fatal("no pending epoch")
	return memory.EpochJob{}
}

func TestMappedMemoryDiscoveryRotatesAndChecksAuthorization(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	writer, err := sqlite.Open(ctx, path)
	require.NoError(t, err)
	defer writer.Close()
	reader, err := sqlite.OpenEpochReader(ctx, path)
	require.NoError(t, err)
	defer reader.Close()
	writer.EnableFeishuEpochs()
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_group"}
	base := scopeFor(cfg, incoming{chat: "oc_group", group: true})
	otherApp, otherAccount := base, base
	otherApp.AppID, otherAccount.UserOpenID = "cli_other", "ou_other"
	revoked, privateScope := base, base
	revoked.ChatID, privateScope.ChatKind = "oc_revoked", "p2p"
	var group, private conversation.Key
	for _, scope := range []sqlite.FeishuScope{otherApp, base, revoked, privateScope, otherAccount} {
		key, err := writer.ResolveFeishuKey(ctx, scope)
		require.NoError(t, err)
		if scope == base {
			group = key
		}
		if scope == privateScope {
			private = key
		}
		id, err := writer.BeginTurn(ctx, key, "fixture")
		require.NoError(t, err)
		require.NoError(t, writer.FinishTurn(ctx, key, id, "reply"))
	}
	history := NewHistory(writer, cfg, zap.NewNop())
	// One mapping per poll reaches the next authorized source even when an
	// earlier source remains pending, and an unlisted mapping yields no job.
	var keys []conversation.Key
	var epochs []int64
	for range 5 {
		for job := range history.Pending(reader)(ctx, 1) {
			e, err := job.Source.Epoch(ctx, job.ID)
			require.NoError(t, err)
			keys = append(keys, e.Key)
			epochs = append(epochs, job.ID)
		}
	}
	require.Equal(t, []conversation.Key{group, private, group}, keys)
	require.NotEqual(t, epochs[0], epochs[1])
	require.Equal(t, epochs[0], epochs[2])
	reopened := NewHistory(writer, cfg, zap.NewNop())
	require.Equal(t, epochs[0], nextJob(t, reopened, reader).ID)
}

// The workspace loader remains independent of automatic extraction.
func TestHistoryOnlyLoadsExistingWorkspaceMemory(t *testing.T) {
	history := testHistory(t, fixtureConfig)
	b := bot{cfg: fixtureConfig, history: history, imageRoot: filepath.Join(t.TempDir(), "images"), logger: zap.NewNop(),
		loadMemory: func(context.Context) string { return "shared notes fixture" },
		model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
			require.Contains(t, messages[0].Content, "shared notes fixture")
			return "fixture reply", nil
		}),
		reply: func(context.Context, incoming, string) error { return nil },
	}
	b.turn(t.Context(), incoming{chat: "oc_private", id: "om_fixture", text: "history only", privateAuthorized: true})
	ctx := t.Context()
	mappings, err := history.writer.ListFeishuMappings(ctx, b.cfg.AppID, b.cfg.UserOpenID, 0, 10)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	mapped := mappings[0]
	source, err := history.writer.BindFeishuEpochs(ctx, mapped.Key, mapped.Scope, history.authorize)
	require.NoError(t, err)
	_, err = source.NextPendingEpoch(ctx, 0)
	require.ErrorIs(t, err, sql.ErrNoRows)
}
