package sqlite

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

func TestFeishuKeyMigrationPreservesTelegramContext(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	require.NoError(t, privateFiles(path))
	conn, err := openWriter(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	migrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, 21)
	require.NoError(t, err)
	legacy := &Store{conn: conn, q: db.New(conn)}
	topic := conversation.Key{ChatID: -100123, ThreadID: 42}
	require.NoError(t, legacy.ResetContext(ctx, topic))
	id, err := legacy.BeginTurn(ctx, topic, "legacy question")
	require.NoError(t, err)
	require.NoError(t, legacy.FinishTurn(ctx, topic, id, "legacy answer"))
	session, err := legacy.RoutingSessionID(ctx, topic)
	require.NoError(t, err)
	state, err := legacy.LoadContext(ctx, topic)
	require.NoError(t, err)
	saved, err := legacy.SaveCompaction(ctx, topic, state, id, "legacy summary")
	require.NoError(t, err)
	require.True(t, saved)

	code := 7
	job := conversation.ShellJob{
		ID: "existing-job", Name: "report", State: conversation.ShellExited, ExitCode: &code,
		ShellJobOutput: conversation.ShellJobOutput{Stdout: "fixture output", Stderr: "fixture error", Truncated: true},
	}
	generation, err := legacy.ShellGeneration(ctx, topic)
	require.NoError(t, err)
	require.Positive(t, generation)
	jobScope := conversation.ShellJobScope{Key: topic, Generation: generation}
	created, err := legacy.CreateShellJob(ctx, jobScope, job.ID, job.Name)
	require.NoError(t, err)
	require.True(t, created)
	queued, err := legacy.RecordShellExit(ctx, jobScope, job)
	require.NoError(t, err)
	require.True(t, queued)

	due := time.Unix(1800000000, 0).UTC()
	ticker := conversation.Ticker{Name: "report", Description: "check report", IntervalMinutes: 3, NextAt: due}
	require.NoError(t, legacy.SetTicker(ctx, topic, ticker))
	fired, err := legacy.FireTickers(ctx, topic.ChatID, due, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	ticker.NextAt = due.Add(3 * time.Minute)
	readTickerEvent := func(store *Store) db.SessionTickerEvent {
		t.Helper()
		var event db.SessionTickerEvent
		require.NoError(t, store.conn.QueryRowContext(ctx, `SELECT id, chat_id, thread_id, name, description,
			scheduled_at, announced, last_trigger FROM session_ticker_events WHERE chat_id = ? AND thread_id = ?`,
			topic.ChatID, topic.ThreadID).Scan(&event.ID, &event.ChatID, &event.ThreadID, &event.Name,
			&event.Description, &event.ScheduledAt, &event.Announced, &event.LastTrigger))
		return event
	}
	event := readTickerEvent(legacy)
	require.Zero(t, event.Announced)

	var epochID int64
	require.NoError(t, legacy.EnableEpochs(ctx, func(id int64) { epochID = id }))
	finishTurn := func(input string) int64 {
		t.Helper()
		turnID, err := legacy.BeginTurn(ctx, topic, input)
		require.NoError(t, err)
		require.NoError(t, legacy.FinishTurn(ctx, topic, turnID, "answer"))
		return turnID
	}
	extracted := finishTurn("already extracted")
	require.Positive(t, epochID)
	require.NoError(t, legacy.AdvanceEpochMemory(ctx, epochID, extracted))
	pending := finishTurn("awaiting extraction")
	wantEpoch := conversation.Epoch{
		ID: epochID, Key: topic, Summary: "legacy summary", BaseThroughID: id, OwnedAfterID: id,
		CurrentVersion: pending, MemoryVersion: extracted,
	}

	assertBackground := func(store *Store) {
		t.Helper()
		gotJob, err := store.ReadShellJob(ctx, jobScope, job.ID)
		require.NoError(t, err)
		assert.Equal(t, job, gotJob)
		threads, err := store.PendingShellCompletionTopics(ctx, topic.ChatID, 10)
		require.NoError(t, err)
		assert.Equal(t, []int{topic.ThreadID}, threads)
		tickers, err := store.ListTickers(ctx, topic, due)
		require.NoError(t, err)
		assert.Equal(t, []conversation.Ticker{ticker}, tickers)
		assert.Equal(t, event, readTickerEvent(store))
		epoch, err := store.Epoch(ctx, epochID)
		require.NoError(t, err)
		assert.Equal(t, wantEpoch, epoch)
		active, err := store.q.ActiveEpoch(ctx, db.ActiveEpochParams{ChatID: topic.ChatID, ThreadID: int64(topic.ThreadID)})
		require.NoError(t, err)
		assert.Equal(t, epochID, active.ID)
	}
	assertBackground(legacy)
	require.NoError(t, legacy.Close())

	store, err := Open(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	state, err = store.LoadContext(ctx, topic)
	require.NoError(t, err)
	assert.Equal(t, conversation.ContextState{LastID: pending, ThroughID: id, Summary: "legacy summary"}, state)
	gotSession, err := store.RoutingSessionID(ctx, topic)
	require.NoError(t, err)
	assert.Equal(t, session, gotSession)
	turns, err := store.OldestTurns(ctx, topic, 0, id, 1)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	assert.Equal(t, id, turns[0].ID)
	assert.Equal(t, "legacy question", turns[0].User)
	assert.Equal(t, "legacy answer", turns[0].Assistant)
	assertBackground(store)

	scope := FeishuScope{AppID: "cli_fixture", UserOpenID: "ou_fixture", ChatID: "oc_fixture", ChatKind: "group"}
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	resolved, err := store.LoadFeishuScope(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, scope, resolved)
	assertBackground(store)
}

func TestFeishuKeyMigrationRejectsOccupiedBackgroundNamespace(t *testing.T) {
	ctx := t.Context()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "history.sqlite3"))
	require.NoError(t, err)
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	migrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, 21)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `INSERT INTO shell_jobs
		(id, chat_id, thread_id, generation, state, exit_code, completion_pending)
		VALUES ('reserved', 0, -1, 0, 'exited', 7, 1)`)
	require.NoError(t, err)

	_, err = provider.UpTo(ctx, 22)
	require.ErrorContains(t, err, "CHECK constraint failed")
	version, err := provider.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 21, version)
	var pending int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT completion_pending FROM shell_jobs
		WHERE id = 'reserved' AND chat_id = 0 AND thread_id = -1`).Scan(&pending))
	assert.Equal(t, 1, pending)
	var artifacts int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM sqlite_schema WHERE name = 'feishu_conversation_keys') +
		(SELECT count(*) FROM sqlite_temp_schema WHERE name = 'feishu_key_migration_guard')`).Scan(&artifacts))
	assert.Zero(t, artifacts)
}

func TestFeishuConversationKeyResolution(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	conn, err := openWriter(path)
	require.NoError(t, err)
	other := &Store{conn: conn, q: db.New(conn)}
	t.Cleanup(func() { _ = other.Close() })

	scope := FeishuScope{AppID: "cli_app", UserOpenID: "ou_user", ChatID: "oc_chat", ChatKind: "p2p"}
	type resolution struct {
		key conversation.Key
		err error
	}
	results := make(chan resolution, 8)
	for i := range cap(results) {
		go func(writer *Store) {
			key, err := writer.ResolveFeishuKey(ctx, scope)
			results <- resolution{key: key, err: err}
		}([]*Store{store, other}[i%2])
	}
	first := <-results
	require.NoError(t, first.err)
	require.True(t, isFeishuConversationKey(first.key))
	for range cap(results) - 1 {
		got := <-results
		require.NoError(t, got.err)
		assert.Equal(t, first.key, got.key)
	}

	require.NoError(t, other.Close())
	require.NoError(t, store.Close())
	reopened, err := Open(ctx, path)
	require.NoError(t, err)
	defer reopened.Close()
	key, err := reopened.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	assert.Equal(t, first.key, key)
	gotScope, err := reopened.LoadFeishuScope(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, scope, gotScope)
	_, err = reopened.LoadFeishuScope(ctx, conversation.Key{ThreadID: key.ThreadID - 1})
	assert.ErrorIs(t, err, sql.ErrNoRows)
	_, err = reopened.LoadFeishuScope(ctx, conversation.Key{ChatID: -100123, ThreadID: 42})
	assert.Error(t, err)
	invalid := scope
	invalid.UserOpenID = ""
	invalidKey, err := reopened.ResolveFeishuKey(ctx, invalid)
	assert.Error(t, err)
	assert.Zero(t, invalidKey)
}

func TestFeishuAndTelegramTurnIsolation(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "history.sqlite3"))
	require.NoError(t, err)
	defer store.Close()
	var epochs []int64
	require.NoError(t, store.EnableEpochs(ctx, func(id int64) { epochs = append(epochs, id) }))

	keys := []conversation.Key{{ChatID: -100123, ThreadID: 42}, {ChatID: -100123, ThreadID: 43}}
	scopes := []FeishuScope{
		{"cli_app", "ou_user", "oc_chat", "p2p"},
		{"cli_app", "ou_user", "oc_chat", "group"},
		{"cli_app", "ou_user", "oc_other", "group"},
		{"cli_other", "ou_user", "oc_chat", "p2p"},
		{"cli_app", "ou_other", "oc_chat", "p2p"},
	}
	for _, scope := range scopes {
		key, err := store.ResolveFeishuKey(ctx, scope)
		require.NoError(t, err)
		require.NotContains(t, keys, key)
		keys = append(keys, key)
	}

	for _, owner := range keys {
		id, err := store.BeginTurn(ctx, owner, "question")
		require.NoError(t, err)
		for _, other := range keys {
			if other == owner {
				continue
			}
			turns, err := store.NewestTurns(ctx, other, id-1, id, 1)
			require.NoError(t, err)
			assert.Empty(t, turns)
			assert.Error(t, store.AddTurnInputs(ctx, other, id, "foreign input"))
			assert.Error(t, store.FinishTurn(ctx, other, id, "foreign answer"))
		}
		beforeFinish := len(epochs)
		require.NoError(t, store.FinishTurn(ctx, owner, id, "own answer"))
		if isFeishuConversationKey(owner) {
			assert.Len(t, epochs, beforeFinish)
			var excluded int
			require.NoError(t, store.conn.QueryRowContext(ctx,
				"SELECT memory_excluded FROM turns WHERE id = ?", id).Scan(&excluded))
			assert.Equal(t, 1, excluded)
		}
		turns, err := store.OldestTurns(ctx, owner, id-1, id, 1)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		assert.Equal(t, "question", turns[0].User)
		assert.Equal(t, "own answer", turns[0].Assistant)
	}
}
