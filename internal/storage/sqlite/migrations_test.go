package sqlite

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/generatedid"
)

func TestWorkspaceMigrations(t *testing.T) {
	t.Run("upgrade preserves data and failed step rolls back", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), Filename)
		writer, _, err := openWriter(path, true)
		require.NoError(t, err)
		defer writer.Close()
		const baseline = "migrations/00001_workspace.sql"
		sql, err := workspaceMigrations.ReadFile(baseline)
		require.NoError(t, err)
		old := fstest.MapFS{baseline: {Data: sql}}
		require.NoError(t, prepareSchema(ctx, writer, old, path, true))
		_, err = writer.ExecContext(ctx, `INSERT INTO channel_chats
			(channel,connector_key,principal_key,external_chat_key,chat_kind,display_name)
			VALUES ('telegram','bot:1','2','3','private','before upgrade')`)
		require.NoError(t, err)

		const next = "migrations/00002_test_upgrade.sql"
		const change = `-- +goose Up
ALTER TABLE channel_chats ADD COLUMN migrated_name TEXT;
UPDATE channel_chats SET migrated_name = display_name;
`
		future := fstest.MapFS{baseline: {Data: sql}, next: {Data: []byte(change + "INSERT INTO missing_table VALUES (1);\n")}}
		require.ErrorContains(t, prepareSchema(ctx, writer, future, path, false), "missing_table")
		require.NoError(t, prepareSchema(ctx, writer, old, path, false))
		var columns int
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('channel_chats') WHERE name='migrated_name'`).Scan(&columns))
		assert.Zero(t, columns)

		future[next] = &fstest.MapFile{Data: []byte(change)}
		require.NoError(t, prepareSchema(ctx, writer, future, path, false))
		require.NoError(t, prepareSchema(ctx, writer, future, path, false))
		require.ErrorContains(t, prepareSchema(ctx, writer, old, path, false), "unsupported workspace schema version 2")
		var preserved string
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT migrated_name FROM channel_chats WHERE id=1`).Scan(&preserved))
		assert.Equal(t, "before upgrade", preserved)
	})

	t.Run("startup upgrades a version 1 single database and preserves conversation data", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), Filename)
		writer, _, err := openWriter(path, true)
		require.NoError(t, err)
		t.Cleanup(func() { _ = writer.Close() })
		const baseline = "migrations/00001_workspace.sql"
		sql, err := workspaceMigrations.ReadFile(baseline)
		require.NoError(t, err)
		require.NoError(t, prepareSchema(ctx, writer, fstest.MapFS{baseline: {Data: sql}}, path, true))
		const legacyID = "rte_ABCDEFGHIJKLMNOP"
		_, err = writer.ExecContext(ctx, `
			INSERT INTO channel_chats (id,channel,connector_key,principal_key,external_chat_key,chat_kind)
			VALUES (1,'telegram','bot:1','2','3','private');
			INSERT INTO conversations (id,chat_id,external_thread_key,model_ref,routing_session_id,generation)
			VALUES (1,1,'root','fixture/model','`+legacyID+`',4);
			INSERT INTO context_epochs (conversation_id,base_summary) VALUES (1,'retained summary');
			INSERT INTO turns (conversation_id,state,final_text,memory_excluded,started_at,ended_at)
			VALUES (1,'answered','retained answer',0,1,2)`)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		store, err := OpenExisting(ctx, path)
		require.NoError(t, err)
		versions := func(store *Store) (int64, int) {
			migrations, err := fs.Sub(workspaceMigrations, "migrations")
			require.NoError(t, err)
			provider, err := goose.NewProvider(goose.DialectSQLite3, store.db, migrations, goose.WithDisableGlobalRegistry(true))
			require.NoError(t, err)
			current, target, err := provider.GetVersions(ctx)
			require.NoError(t, err)
			assert.GreaterOrEqual(t, target, int64(4))
			assert.Equal(t, target, current)
			var count int
			require.NoError(t, store.db.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version").Scan(&count))
			return current, count
		}
		version, count := versions(store)
		require.NoError(t, store.Close())
		store, err = OpenExisting(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, store.Close()) })
		versionAfter, countAfter := versions(store)
		assert.Equal(t, version, versionAfter)
		assert.Equal(t, count, countAfter)
		scope, err := store.Lookup(ctx, Identity{
			Channel: "telegram", Connector: "bot:1", Principal: "2", Chat: "3", ChatKind: "private", Thread: "root",
		}, allowFixture)
		require.NoError(t, err)
		before, err := store.queries.GetSessionID(ctx, scope.ID())
		require.NoError(t, err)
		assert.True(t, before.Valid)
		assert.Equal(t, legacyID, before.String)
		id, err := store.sessionID(ctx, scope)
		require.NoError(t, err)
		assert.True(t, generatedid.Valid(generatedid.Session, id))
		settings, err := store.Settings(ctx, scope)
		require.NoError(t, err)
		assert.EqualValues(t, 4, settings.Generation)
		require.NotNil(t, settings.Model)
		assert.Equal(t, "fixture/model", *settings.Model)
		epoch, err := store.ActiveEpoch(ctx, scope)
		require.NoError(t, err)
		assert.Equal(t, "retained summary", epoch.Summary)
		rows, err := store.History(ctx, scope, 0, 1, 1)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.NotNil(t, rows[0].FinalText)
		assert.Equal(t, "retained answer", *rows[0].FinalText)
	})

	t.Run("rejects missing and legacy databases without changing files", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), Filename)
		_, err := OpenExisting(ctx, path)
		require.Error(t, err)
		require.NoFileExists(t, path)
		writer, _, err := openWriter(path, true)
		require.NoError(t, err)
		_, err = writer.ExecContext(ctx, `CREATE TABLE goose_db_version (version_id INTEGER); INSERT INTO goose_db_version VALUES (29);`)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		_, err = OpenExisting(ctx, path)
		require.ErrorContains(t, err, "old databases are not migrated")
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})

	t.Run("fresh database can be reopened", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), Filename)
		require.NoError(t, CreateFresh(ctx, path))
		store, err := OpenExisting(ctx, path)
		require.NoError(t, err)
		require.NoError(t, store.Close())
	})
}

// Exercise the actual embedded sequence, not a synthetic jump from an empty
// database. Version 6 can be shipped before later, independent migrations.
func TestWorkspaceMigrationsKeepRestartUpgradeContiguous(t *testing.T) {
	ctx := t.Context()
	entries, err := workspaceMigrations.ReadDir("migrations")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(entries), 6)
	prior := fstest.MapFS{}
	for i, entry := range entries {
		require.True(t, strings.HasPrefix(entry.Name(), fmt.Sprintf("%05d_", i+1)), "noncontiguous migration: %s", entry.Name())
		if i < 5 {
			name := "migrations/" + entry.Name()
			sql, err := workspaceMigrations.ReadFile(name)
			require.NoError(t, err)
			prior[name] = &fstest.MapFile{Data: sql}
		}
	}
	path := filepath.Join(t.TempDir(), Filename)
	writer, _, err := openWriter(path, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	require.NoError(t, prepareSchema(ctx, writer, prior, path, true))
	_, err = writer.ExecContext(ctx, `
		INSERT INTO channel_chats (id,channel,connector_key,principal_key,external_chat_key,chat_kind)
		VALUES (1,'telegram','bot:1','2','3','private');
		INSERT INTO conversations (id,chat_id,external_thread_key,generation) VALUES (1,1,'root',3);
		INSERT INTO context_epochs (conversation_id,base_summary) VALUES (1,'retained summary');
		INSERT INTO turns (id,conversation_id,state,final_text,memory_excluded,started_at,ended_at)
		VALUES (1,1,'answered','retained answer',0,1,2);
		INSERT INTO restart_recovery (conversation_id,message_id,displayed_text) VALUES (1,'23','retained progress');`)
	require.NoError(t, err)
	name := "migrations/" + entries[5].Name()
	sql, err := workspaceMigrations.ReadFile(name)
	require.NoError(t, err)
	prior[name] = &fstest.MapFile{Data: sql}
	require.NoError(t, prepareSchema(ctx, writer, prior, path, false))
	checkRetained := func() {
		var generation, origin int64
		var answer, progress string
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT generation,final_text FROM turns WHERE id=1`).Scan(&generation, &answer))
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT interrupted_turn_row_id,displayed_text FROM restart_recovery WHERE conversation_id=1`).Scan(&origin, &progress))
		assert.EqualValues(t, 3, generation)
		assert.Equal(t, "retained answer", answer)
		assert.Zero(t, origin, "existing markers do not acquire an unverified origin")
		assert.Equal(t, "retained progress", progress)
	}
	checkRetained()
	_, err = writer.ExecContext(ctx, `INSERT INTO conversations(chat_id,external_thread_key,model_ref) VALUES (1,'pinned','synthetic/model')`)
	require.NoError(t, err)
	require.NoError(t, prepareSchema(ctx, writer, workspaceMigrations, path, false))
	require.NoError(t, prepareSchema(ctx, writer, workspaceMigrations, path, false))
	checkRetained()
	var fixed, following int
	require.NoError(t, writer.QueryRowContext(ctx, `SELECT count(*) FROM conversations WHERE model_ref='synthetic/model' AND reasoning_effort='default'`).Scan(&fixed))
	require.NoError(t, writer.QueryRowContext(ctx, `SELECT count(*) FROM conversations WHERE model_ref IS NULL AND reasoning_effort='default'`).Scan(&following))
	assert.Equal(t, 1, fixed)
	assert.Equal(t, 1, following)
	var applied int
	require.NoError(t, writer.QueryRowContext(ctx, `SELECT count(*) FROM goose_db_version WHERE is_applied AND version_id>0`).Scan(&applied))
	assert.Equal(t, len(entries), applied)
}
