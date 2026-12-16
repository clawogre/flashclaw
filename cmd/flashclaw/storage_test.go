package main

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/workspace"
)

func TestTelegramStartupInitializesMissingStorage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	layout := workspace.Layout{WorkDir: dir, DataDir: dir}
	cfg := config.Config{OpenViking: fixtureViking, Telegram: config.Telegram{Token: "fixture", ChatID: 1, UserID: 2}}
	path := filepath.Join(dir, "database", sqlite.Filename)
	legacy := map[string]string{
		filepath.Join(dir, "database", "history.sqlite3"):     "archived history fixture",
		filepath.Join(dir, "memory-state", "rollups.sqlite3"): "archived rollup fixture",
	}
	for file, content := range legacy {
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
		require.NoError(t, os.WriteFile(file, []byte(content), 0600))
	}
	calls := 0
	start := func(ctx context.Context, _ *zap.Logger, _ config.Config, _ workspace.Layout, _ turnModels, storage *sqlite.Channels, receivedPath string, load func(context.Context) string) error {
		calls++
		assert.Equal(t, path, receivedPath)
		assert.NotNil(t, load)
		key := conversation.Key{ChatID: 1}
		identity := sqlite.Identity{Channel: "telegram", Connector: "bot:101", Principal: "2", ChatKind: "private", Chat: "1", Thread: "root"}
		bound, err := storage.Bind(ctx, identity, nil, key, nil, func(context.Context, sqlite.Identity) error { return nil }, false)
		if err != nil {
			return err
		}
		defer bound.Close()
		var data bytes.Buffer
		if err := png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 1, 1))); err != nil {
			return err
		}
		imageID, err := bound.Images.Put(ctx, &data)
		if err != nil {
			return err
		}
		assert.FileExists(t, filepath.Join(dir, "image", imageID[:2], imageID))
		if calls == 1 {
			require.NoError(t, os.RemoveAll(filepath.Join(dir, "image")))
			require.Error(t, bound.Images.CheckStored(ctx, imageID))
			require.NoDirExists(t, filepath.Join(dir, "image"))
			require.NoError(t, png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 2, 1))))
			nextID, err := bound.Images.Put(ctx, &data)
			require.NoError(t, err)
			assert.NotEqual(t, imageID, nextID)
			assert.FileExists(t, filepath.Join(dir, "image", nextID[:2], nextID))
			require.Error(t, bound.Images.CheckStored(ctx, imageID))
		}
		assert.NoDirExists(t, path+".media")
		id, err := bound.History.BeginTurn(ctx, key, "synthetic input")
		if err != nil {
			return err
		}
		return bound.History.FinishTurn(ctx, key, id, "synthetic answer")
	}
	run := func() error {
		return runTelegram(ctx, zap.NewNop(), cfg, layout, nil, turnModels{}, start)
	}

	require.NoFileExists(t, path)
	require.NoDirExists(t, path+".media")
	require.NoError(t, run())
	require.FileExists(t, path)
	require.NoError(t, run())
	require.Equal(t, 2, calls)
	require.NoDirExists(t, path+".media")
	for file, content := range legacy {
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, content, string(data))
	}

	store, err := sqlite.OpenExisting(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	scopes, _, err := store.AuthorizedPage(ctx, "telegram", "bot:101", "2", 0, 10, func(context.Context, sqlite.Identity) error { return nil })
	require.NoError(t, err)
	require.Len(t, scopes, 1)
	rows, err := store.History(ctx, scopes[0].Scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	// This fixture passes no summary model: chat still persists its turns,
	// but cannot claim they were eligible for automatic extraction.
	assert.True(t, rows[0].MemoryExcluded)
}

func TestOpenStorageHonorsServiceCancellation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	layout := workspace.Layout{WorkDir: dir, DataDir: dir}
	path := filepath.Join(dir, "database", sqlite.Filename)
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
	require.NoError(t, sqlite.CreateFresh(ctx, path))

	startup, cancel := context.WithCancel(ctx)
	cancel()
	_, _, _, err := openStorage(startup, config.Storage{}, layout)
	require.ErrorIs(t, err, context.Canceled)
	assert.NoDirExists(t, path+".media")

	store, root, _, err := openStorage(ctx, config.Storage{}, layout)
	require.NoError(t, err)
	require.Nil(t, root)
	require.NoError(t, store.Close())
}

func TestOpenStorageRejectsUnpreparedOrOrphanedState(t *testing.T) {
	for _, tc := range []struct{ name, suffix, want string }{
		{"existing empty file", "", "was not initialized"},
		{"orphaned WAL", "-wal", "must be absent"},
		{"orphaned media", ".media", "must be absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			layout := workspace.Layout{WorkDir: dir, DataDir: dir}
			path := filepath.Join(dir, "database", sqlite.Filename)
			require.NoError(t, os.Mkdir(filepath.Dir(path), 0700))
			if tc.suffix == "" || tc.suffix == "-wal" {
				require.NoError(t, os.WriteFile(path+tc.suffix, nil, 0600))
			} else {
				require.NoError(t, os.Mkdir(path+tc.suffix, 0700))
			}
			_, _, _, err := openStorage(t.Context(), config.Storage{}, layout)
			require.ErrorContains(t, err, tc.want)
			if tc.suffix == "" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				assert.Zero(t, info.Size())
			} else {
				require.NoFileExists(t, path)
				_, err := os.Stat(path + tc.suffix)
				require.NoError(t, err)
			}
		})
	}
}

func TestRetiredMemoryDirectoryDoesNotBlockChatOrExtraction(t *testing.T) {
	ctx := t.Context()
	workspaceDir, dataDir := t.TempDir(), t.TempDir()
	layout := workspace.Layout{WorkDir: workspaceDir, DataDir: dataDir}
	cfg := config.Config{
		Providers:  map[string]config.Provider{"sample": {Backend: "openai-compatible", BaseURL: "https://summary.invalid/v1", APIKey: "fixture"}},
		Model:      config.Model{Ref: "sample/model"},
		OpenViking: fixtureViking,
	}
	logger := zap.NewNop()
	provider, err := modelsFromConfig(cfg, "", nil, logger, layout)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(workspaceDir, "memory"), 0700))
	const note = "retained workspace memory fixture"
	require.NoError(t, os.WriteFile(filepath.Join(workspaceDir, "memory", "MEMORY.md"), []byte(note), 0600))
	// A legacy data/memory obstruction must no longer disable extraction.
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "memory"), nil, 0600))

	key := conversation.Key{ChatID: 1}
	identity := sqlite.Identity{Channel: "telegram", Connector: "bot:101", Principal: "2", ChatKind: "private", Chat: "1", Thread: "root"}
	authorize := func(context.Context, sqlite.Identity) error { return nil }
	started := false
	err = withStorage(ctx, logger, cfg, layout, nil, provider.summaryModel, nil, 1,
		func(ctx context.Context, storage *sqlite.Channels, _ string, load func(context.Context) string) error {
			started = true
			require.NotNil(t, load)
			assert.Contains(t, load(ctx), note)
			bound, err := storage.Bind(ctx, identity, nil, key, nil, authorize, false)
			require.NoError(t, err)
			defer bound.Close()
			id, err := bound.History.BeginTurn(ctx, key, "synthetic input")
			require.NoError(t, err)
			return bound.History.FinishTurn(ctx, key, id, "synthetic answer")
		})
	require.NoError(t, err)
	require.True(t, started)
	store, err := sqlite.OpenExisting(ctx, filepath.Join(dataDir, "database", sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	scope, err := store.Lookup(ctx, identity, authorize)
	require.NoError(t, err)
	rows, err := store.History(ctx, scope, 0, 1<<63-1, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].MemoryExcluded)
}

func TestWorkspaceDiscoveryUsesBothCurrentConnections(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlite.Open(ctx, filepath.Join(dir, sqlite.Filename))
	require.NoError(t, err)
	defer store.Close()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	channels := sqlite.NewChannels(store, sqlite.MediaRoots{Images: root, Attachments: root})
	channels.SetWorkspaceMemory(2)

	telegram := sqlite.Identity{Channel: "telegram", Connector: "bot:101", Principal: "42", ChatKind: "group", Chat: "-123", Thread: "topic:7"}
	feishu := sqlite.Identity{Channel: "feishu", Connector: "cli_fixture", Principal: "ou_actor", ChatKind: "private", Chat: "oc_fixture", Thread: "root"}
	revoked := telegram
	revoked.Chat = "-456"
	otherBot := telegram
	otherBot.Connector = "bot:102"
	later := telegram
	later.Thread = "topic:9"
	ids := []sqlite.Identity{revoked, feishu, otherBot, telegram, later}
	for _, identity := range ids {
		scope, err := store.Resolve(ctx, identity, nil, func(context.Context, sqlite.Identity) error { return nil })
		require.NoError(t, err)
		_, err = store.StartTurn(ctx, scope, sqlite.Input{Body: "synthetic interrupted turn"}, false, time.Now())
		require.NoError(t, err)
	}
	channels.RegisterConnection("telegram", telegram.Connector, telegram.Principal, func(_ context.Context, id sqlite.Identity) error {
		if id != telegram && id != later {
			return sqlite.ErrNotFound
		}
		return nil
	})
	channels.RegisterConnection("feishu", feishu.Connector, feishu.Principal, func(_ context.Context, id sqlite.Identity) error {
		if id != feishu {
			return sqlite.ErrNotFound
		}
		return nil
	})
	require.NoError(t, channels.WaitForConnections(ctx))
	var got []sqlite.Identity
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
	assert.Equal(t, []sqlite.Identity{feishu, telegram, later}, got)
	for _, identity := range []sqlite.Identity{revoked, otherBot} {
		scope, err := store.Lookup(ctx, identity, func(context.Context, sqlite.Identity) error { return nil })
		require.NoError(t, err)
		turns, err := store.History(ctx, scope, 0, 1<<63-1, 1)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		assert.Equal(t, "running", turns[0].State)
	}
}
