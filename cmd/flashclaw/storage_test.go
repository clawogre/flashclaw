package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/workspace"
)

func TestTelegramStartupRequiresPreparedStorage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	layout := workspace.Layout{WorkDir: dir, DataDir: dir}
	cfg := config.Config{Telegram: config.Telegram{Token: "fixture", ChatID: 1, UserID: 2}}
	path := filepath.Join(dir, "database", single.Filename)
	legacy := map[string]string{
		filepath.Join(dir, "database", "history.sqlite3"):     "archived history fixture",
		filepath.Join(dir, "memory-state", "rollups.sqlite3"): "archived rollup fixture",
	}
	for file, content := range legacy {
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
		require.NoError(t, os.WriteFile(file, []byte(content), 0600))
	}
	calls := 0
	start := func(ctx context.Context, _ *zap.Logger, _ config.Config, _ workspace.Layout, _ turnModels, storage *single.Channels, receivedPath string, load func(context.Context) string) error {
		calls++
		assert.Equal(t, path, receivedPath)
		assert.Nil(t, load)
		key := conversation.Key{ChatID: 1}
		identity := single.Identity{Channel: "telegram", Connector: "bot:101", Principal: "2", ChatKind: "private", Chat: "1", Thread: "root"}
		bound, err := storage.Bind(ctx, identity, nil, key, nil, func(context.Context, single.Identity) error { return nil }, false)
		if err != nil {
			return err
		}
		defer bound.Media.Close()
		id, err := bound.History.BeginTurn(ctx, key, "synthetic input")
		if err != nil {
			return err
		}
		return bound.History.FinishTurn(ctx, key, id, "synthetic answer")
	}
	run := func() error {
		return runTelegram(ctx, zap.NewNop(), cfg, layout, nil, turnModels{}, start)
	}

	require.ErrorContains(t, run(), "open prepared workspace database")
	require.Zero(t, calls)
	require.NoFileExists(t, path)
	require.NoDirExists(t, path+".media")

	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.ErrorContains(t, run(), "was not initialized")
	require.Zero(t, calls)
	require.NoError(t, os.Remove(path))
	require.NoError(t, initStorage(ctx, cfg.Storage, layout))
	require.ErrorContains(t, initStorage(ctx, cfg.Storage, layout), "must be absent")
	require.NoError(t, run())
	require.Equal(t, 1, calls)
	require.DirExists(t, path+".media")
	for file, content := range legacy {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, content, string(data))
	}

	store, err := single.OpenExisting(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	scopes, _, err := store.AuthorizedPage(ctx, "telegram", "bot:101", "2", 0, 10, func(context.Context, single.Identity) error { return nil })
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	rows, err := store.History(ctx, scopes[0].Scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].MemoryExcluded)
}

func TestWorkspaceMemoryStartupFailureKeepsChatAndReadableMemory(t *testing.T) {
	ctx := t.Context()
	workspaceDir, dataDir := t.TempDir(), t.TempDir()
	layout := workspace.Layout{WorkDir: workspaceDir, DataDir: dataDir}
	cfg := config.Config{
		Providers: map[string]config.Provider{"sample": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "fixture"}},
		Model:     config.Model{Ref: "sample/model"},
	}
	cfg.Memory.Enabled = true
	logger := zap.NewNop()
	provider, err := modelsFromConfig(cfg, "", nil, logger, layout)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(workspaceDir, "memory"), 0700))
	const note = "retained workspace memory fixture"
	require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, "memory", "MEMORY.md"), []byte(note), 0600))
	// A regular file where the generated memory directory should be makes the worker unavailable.
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "memory"), nil, 0600))
	require.NoError(t, initStorage(ctx, cfg.Storage, layout))

	key := conversation.Key{ChatID: 1}
	identity := single.Identity{Channel: "telegram", Connector: "bot:101", Principal: "2", ChatKind: "private", Chat: "1", Thread: "root"}
	authorize := func(context.Context, single.Identity) error { return nil }
	started := false
	err = withStorage(ctx, logger, cfg, layout, nil, provider.summaryModel, 1,
		func(ctx context.Context, storage *single.Channels, _ string, load func(context.Context) string) error {
			started = true
			require.NotNil(t, load)
			assert.Contains(t, load(ctx), note)
			bound, err := storage.Bind(ctx, identity, nil, key, nil, authorize, false)
			require.NoError(t, err)
			defer bound.Media.Close()
			id, err := bound.History.BeginTurn(ctx, key, "synthetic input")
			require.NoError(t, err)
			return bound.History.FinishTurn(ctx, key, id, "synthetic answer")
		})
	require.NoError(t, err)
	require.True(t, started)
	store, err := single.OpenExisting(ctx, filepath.Join(dataDir, "database", single.Filename))
	require.NoError(t, err)
	defer store.Close()
	scope, err := store.Lookup(ctx, identity, authorize)
	require.NoError(t, err)
	rows, err := store.History(ctx, scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].MemoryExcluded)
}

func TestWorkspaceDiscoveryUsesBothCurrentConnections(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := single.Open(ctx, filepath.Join(dir, single.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	channels := single.NewChannels(store, root)
	channels.SetWorkspaceMemory(2)

	telegram := single.Identity{Channel: "telegram", Connector: "bot:101", Principal: "42", ChatKind: "group", Chat: "-123", Thread: "topic:7"}
	feishu := single.Identity{Channel: "feishu", Connector: "cli_fixture", Principal: "ou_actor", ChatKind: "private", Chat: "oc_fixture", Thread: "root"}
	revoked := telegram
	revoked.Chat = "-456"
	otherBot := telegram
	otherBot.Connector = "bot:102"
	later := telegram
	later.Thread = "topic:9"
	ids := []single.Identity{revoked, feishu, otherBot, telegram, later}
	for _, identity := range ids {
		scope, err := store.Resolve(ctx, identity, nil, func(context.Context, single.Identity) error { return nil })
		require.NoError(t, err)
		_, err = store.StartTurn(ctx, scope, single.Input{Body: "synthetic interrupted turn"}, false, time.Now())
		require.NoError(t, err)
	}
	channels.RegisterConnection("telegram", telegram.Connector, telegram.Principal, func(_ context.Context, id single.Identity) error {
		if id != telegram && id != later {
			return single.ErrNotFound
		}
		return nil
	})
	channels.RegisterConnection("feishu", feishu.Connector, feishu.Principal, func(_ context.Context, id single.Identity) error {
		if id != feishu {
			return single.ErrNotFound
		}
		return nil
	})
	require.NoError(t, channels.WaitForConnections(ctx))
	var got []single.Identity
	cursor := int64(0)
	for range len(ids) {
		page, next, err := channels.WorkspaceScopes(ctx, cursor, 1)
		require.NoError(t, err)
		if next == cursor {
			break
		}
		require.Greater(t, next, cursor)
		require.LessOrEqual(t, len(page), 1)
		for _, item := range page {
			got = append(got, item.Identity)
			turns, err := store.History(ctx, item.Scope, 0, 1<<63-1, 1)
			require.NoError(t, err)
			require.Len(t, turns, 1)
			assert.Equal(t, "unfinished", turns[0].State)
		}
		cursor = next
	}
	assert.Equal(t, []single.Identity{feishu, telegram, later}, got)
	for _, identity := range []single.Identity{revoked, otherBot} {
		scope, err := store.Lookup(ctx, identity, func(context.Context, single.Identity) error { return nil })
		require.NoError(t, err)
		turns, err := store.History(ctx, scope, 0, 1<<63-1, 1)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		assert.Equal(t, "running", turns[0].State)
	}
}
