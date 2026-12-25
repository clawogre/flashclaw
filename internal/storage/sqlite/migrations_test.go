package sqlite

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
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

func TestTickerSecondMigrationPreservesAndFiresSchedules(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), Filename)
	writer, _, err := openWriter(path, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	entries, err := workspaceMigrations.ReadDir("migrations")
	require.NoError(t, err)
	prior := fstest.MapFS{}
	for _, entry := range entries {
		if entry.Name() == "00014_ticker_seconds.sql" {
			break
		}
		name := "migrations/" + entry.Name()
		data, err := workspaceMigrations.ReadFile(name)
		require.NoError(t, err)
		prior[name] = &fstest.MapFile{Data: data}
	}
	require.Len(t, prior, 13)
	require.NoError(t, prepareSchema(ctx, writer, prior, path, true))
	_, err = writer.ExecContext(ctx, `
		INSERT INTO channel_chats (id,channel,connector_key,principal_key,external_chat_key,chat_kind)
		VALUES (1,'telegram','bot:1','2','3','private');
		INSERT INTO conversations (id,chat_id,external_thread_key) VALUES (1,1,'root');
		INSERT INTO session_tickers (conversation_id,name,description,interval_ns,next_at,expires_at,command,origin_turn_id)
		VALUES (1,'legacy','legacy timer',180000000000,900000000000,1080000000000,'echo fixture',42);
		INSERT INTO ticker_events (conversation_id,ticker_name,description,scheduled_at,is_last_trigger,origin_turn_id)
		VALUES (1,'legacy','pending before migration',300000000000,0,42);`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	store, err := OpenExisting(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	scope, err := store.Lookup(ctx, Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", Chat: "3", ChatKind: "private", Thread: "root"}, allowFixture)
	require.NoError(t, err)
	plans, err := store.ListTickers(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, []conversation.Ticker{{Name: "legacy", Description: "legacy timer", IntervalMinutes: 3,
		NextAt: time.Unix(900, 0).UTC(), ExpiresAt: new(time.Unix(1080, 0).UTC()), Command: new("echo fixture")}}, plans)
	var origin, pending int
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT origin_turn_id FROM session_tickers WHERE name='legacy'`).Scan(&origin))
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM ticker_events WHERE ticker_name='legacy' AND origin_turn_id=42`).Scan(&pending))
	require.Equal(t, 42, origin)
	require.Equal(t, 1, pending)

	// The database guards forward progress, not product policy. Keep the
	// actual timer creation API strict even when the backing table is relaxed.
	const probe = `INSERT INTO session_tickers (conversation_id,name,description,interval_ns,next_at)
		VALUES (1,'constraint-probe','fixture',?,0)`
	for _, interval := range []time.Duration{time.Second, 31 * 24 * time.Hour} {
		_, err := store.db.ExecContext(ctx, probe, int64(interval))
		require.NoError(t, err)
		_, err = store.db.ExecContext(ctx, `DELETE FROM session_tickers WHERE name='constraint-probe'`)
		require.NoError(t, err)
		minutes, seconds := conversation.NewTickerInterval(interval)
		require.ErrorContains(t, store.SetTicker(ctx, scope, conversation.Ticker{Name: "constraint-probe", Description: "fixture",
			IntervalMinutes: minutes, IntervalSeconds: seconds, NextAt: time.Unix(600, 0)}), "invalid ticker plan")
	}
	for _, interval := range []int64{0, -1} {
		_, err := store.db.ExecContext(ctx, probe, interval)
		require.ErrorContains(t, err, "CHECK constraint failed")
	}

	due := time.Unix(600, 0).UTC()
	require.NoError(t, store.SetTicker(ctx, scope, conversation.Ticker{Name: "seconds", Description: "second-scale fixture", IntervalSeconds: 30, NextAt: due}))
	for _, tc := range []struct {
		at    time.Time
		count int
	}{{due.Add(-time.Second), 0}, {due, 1}, {due.Add(29 * time.Second), 0}, {due.Add(30 * time.Second), 1}} {
		fired, err := store.FireTickers(ctx, scope, tc.at, 8)
		require.NoError(t, err)
		require.Equal(t, tc.count, fired)
	}
	plans, err = store.ListTickers(ctx, scope)
	require.NoError(t, err)
	require.Len(t, plans, 2)
	for _, plan := range plans {
		if plan.Name == "seconds" {
			require.Equal(t, 30, plan.IntervalSeconds)
			require.Zero(t, plan.IntervalMinutes)
			require.Equal(t, due.Add(time.Minute), plan.NextAt)
		}
	}

	// An old binary cannot just open the forward-migrated database. The
	// explicit Down migration must leave incompatible plans untouched.
	require.Error(t, prepareSchema(ctx, store.db, prior, path, false))
	provider := migrationTestAtVersion(t, store, 14)
	_, err = provider.DownTo(ctx, 13)
	require.ErrorContains(t, err, "CHECK constraint failed")
	current, _, err := provider.GetVersions(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 14, current)
	var stillStored int64
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT interval_ns FROM session_tickers WHERE name='seconds'`).Scan(&stillStored))
	require.EqualValues(t, 30*time.Second, stillStored)

	// This fixture explicitly removes the incompatible plan; do not do this
	// implicitly in a migration or use a real workspace database in the test.
	_, err = store.db.ExecContext(ctx, `DELETE FROM session_tickers WHERE name='seconds'`)
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, 13)
	require.NoError(t, err)
	require.NoError(t, prepareSchema(ctx, store.db, prior, path, false))
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT origin_turn_id FROM session_tickers WHERE name='legacy'`).Scan(&origin))
	require.NoError(t, store.db.QueryRowContext(ctx, `SELECT count(*) FROM ticker_events WHERE ticker_name='legacy' AND origin_turn_id=42`).Scan(&pending))
	require.Equal(t, 42, origin)
	require.Equal(t, 1, pending)
}

// OpenExisting still exercises the forward upgrade to the current schema.
// Pin the version under test so the rollback assertion names the intended step.
func migrationTestAtVersion(t *testing.T, store *Store, version int64) *goose.Provider {
	t.Helper()
	ctx := t.Context()
	source, err := fs.Sub(workspaceMigrations, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, store.db, source, goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, version)
	require.NoError(t, err)
	current, _, err := provider.GetVersions(ctx)
	require.NoError(t, err)
	require.Equal(t, version, current)
	return provider
}
