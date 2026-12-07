package sqlite

import (
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		require.NoError(t, prepareSchema(ctx, writer, old, true, false))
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
		require.ErrorContains(t, prepareSchema(ctx, writer, future, false, false), "run migrate-storage")
		require.ErrorContains(t, prepareSchema(ctx, writer, future, false, true), "missing_table")
		require.NoError(t, prepareSchema(ctx, writer, old, false, false))
		var columns int
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('channel_chats') WHERE name='migrated_name'`).Scan(&columns))
		assert.Zero(t, columns)

		future[next] = &fstest.MapFile{Data: []byte(change)}
		require.NoError(t, prepareSchema(ctx, writer, future, false, true))
		require.NoError(t, prepareSchema(ctx, writer, future, false, true))
		require.NoError(t, prepareSchema(ctx, writer, future, false, false))
		require.ErrorContains(t, prepareSchema(ctx, writer, old, false, false), "unsupported workspace schema version 2")
		var preserved string
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT migrated_name FROM channel_chats WHERE id=1`).Scan(&preserved))
		assert.Equal(t, "before upgrade", preserved)
	})

	t.Run("rejects missing and legacy databases without changing files", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), Filename)
		require.Error(t, MigrateExisting(ctx, path))
		require.NoFileExists(t, path)
		writer, _, err := openWriter(path, true)
		require.NoError(t, err)
		_, err = writer.ExecContext(ctx, `CREATE TABLE goose_db_version (version_id INTEGER); INSERT INTO goose_db_version VALUES (29);`)
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		require.ErrorContains(t, MigrateExisting(ctx, path), "old databases are not migrated")
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})

	t.Run("fresh database can be reopened and migrated without changes", func(t *testing.T) {
		ctx := t.Context()
		path := filepath.Join(t.TempDir(), Filename)
		require.NoError(t, CreateFresh(ctx, path))
		require.NoError(t, MigrateExisting(ctx, path))
		store, err := OpenExisting(ctx, path)
		require.NoError(t, err)
		require.NoError(t, store.Close())
	})
}
