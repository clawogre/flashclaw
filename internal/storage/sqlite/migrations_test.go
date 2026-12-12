package sqlite

import (
	"io/fs"
	"os"
	"path/filepath"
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
