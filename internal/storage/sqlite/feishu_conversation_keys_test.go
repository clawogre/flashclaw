package sqlite

import (
	"context"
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
	t.Run("v26.12.22 schema 19", func(t *testing.T) {
		testFeishuKeyMigrationPreservesTelegramContext(t, 19, []int64{20, 21, 22, 23, 24})
	})
	t.Run("schema 21", func(t *testing.T) {
		testFeishuKeyMigrationPreservesTelegramContext(t, 21, []int64{22, 23, 24})
	})
}

func testFeishuKeyMigrationPreservesTelegramContext(t *testing.T, version int64, wantMigrations []int64) {
	t.Helper()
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
	_, err = provider.UpTo(ctx, version)
	require.NoError(t, err)
	actualVersion, err := provider.GetDBVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, version, actualVersion)

	const (
		id        int64 = 10
		extracted int64 = 11
		pending   int64 = 12
		epochID   int64 = 3
		session         = "legacy-routing-session"
		summary         = "legacy summary"
	)
	topic := conversation.Key{ChatID: -100123, ThreadID: 42}
	code := 7
	job := conversation.ShellJob{
		ID: "existing-job", Name: "report", State: conversation.ShellExited, ExitCode: &code,
		Stdout: "fixture output", Stderr: "fixture error", Truncated: true,
	}
	jobScope := conversation.ShellJobScope{Key: topic, Generation: 1}
	due := time.Unix(1800000000, 0).UTC()
	interval := 3 * time.Minute
	ticker := conversation.Ticker{Name: "report", Description: "check report", IntervalMinutes: 3, NextAt: due.Add(interval)}
	event := db.SessionTickerEvent{
		ID: 8, ChatID: topic.ChatID, ThreadID: int64(topic.ThreadID),
		Name: ticker.Name, Description: ticker.Description, ScheduledAt: due.UnixNano(),
	}
	wantEpoch := conversation.Epoch{
		ID: epochID, Key: topic, Summary: summary, BaseThroughID: id, OwnedAfterID: id,
		CurrentVersion: pending, MemoryVersion: extracted,
	}

	// Use the column set from v26.12.22. The current BeginTurn uses
	// memory_excluded, which was added in migration 21.
	seed := func(query string, args ...any) {
		t.Helper()
		_, err := conn.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	seed(`INSERT INTO turns (id, chat_id, thread_id, user_text, assistant_text)
		VALUES (?, ?, ?, 'legacy question', 'legacy answer'),
		(?, ?, ?, 'already extracted', 'answer'), (?, ?, ?, 'awaiting extraction', 'answer')`,
		id, topic.ChatID, topic.ThreadID, extracted, topic.ChatID, topic.ThreadID, pending, topic.ChatID, topic.ThreadID)
	seed(`INSERT INTO conversation_contexts (chat_id, thread_id, through_id, summary, shell_generation, routing_session_id)
		VALUES (?, ?, ?, ?, ?, ?)`, topic.ChatID, topic.ThreadID, id, summary, jobScope.Generation, session)
	seed(`INSERT INTO shell_jobs (id, chat_id, thread_id, generation, name, state, exit_code, stdout, stderr, truncated, completion_pending)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
		job.ID, topic.ChatID, topic.ThreadID, jobScope.Generation, job.Name, job.State, code, []byte(job.Stdout), []byte(job.Stderr), job.Truncated)
	seed(`INSERT INTO session_tickers (chat_id, thread_id, name, description, interval_ns, next_at)
		VALUES (?, ?, ?, ?, ?, ?)`, topic.ChatID, topic.ThreadID, ticker.Name, ticker.Description, interval.Nanoseconds(), ticker.NextAt.UnixNano())
	seed(`INSERT INTO session_ticker_events (id, chat_id, thread_id, name, description, scheduled_at, announced, last_trigger)
		VALUES (?, ?, ?, ?, ?, ?, 0, 0)`, event.ID, event.ChatID, event.ThreadID, event.Name, event.Description, event.ScheduledAt)
	seed(`INSERT INTO context_epochs
		(id, chat_id, thread_id, base_through_id, owned_after_id, current_version, memory_version, summary, active)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)`, epochID, topic.ChatID, topic.ThreadID, id, id, pending, extracted, summary)

	readTickerEvent := func(store *Store) db.SessionTickerEvent {
		t.Helper()
		var got db.SessionTickerEvent
		require.NoError(t, store.conn.QueryRowContext(ctx, `SELECT id, chat_id, thread_id, name, description,
			scheduled_at, announced, last_trigger FROM session_ticker_events WHERE chat_id = ? AND thread_id = ?`,
			topic.ChatID, topic.ThreadID).Scan(&got.ID, &got.ChatID, &got.ThreadID, &got.Name,
			&got.Description, &got.ScheduledAt, &got.Announced, &got.LastTrigger))
		return got
	}
	assertBackground := func(store *Store) {
		t.Helper()
		gotJob, err := store.ReadShellJob(ctx, jobScope, job.ID)
		require.NoError(t, err)
		assert.Equal(t, job, gotJob)
		var completionPending int
		require.NoError(t, store.conn.QueryRowContext(ctx, `SELECT completion_pending FROM shell_jobs
			WHERE id = ? AND chat_id = ? AND thread_id = ? AND generation = ?`,
			job.ID, jobScope.ChatID, jobScope.ThreadID, jobScope.Generation).Scan(&completionPending))
		assert.Equal(t, 1, completionPending)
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
	if version == 21 {
		assertBackground(&Store{conn: conn, q: db.New(conn)})
	}
	require.NoError(t, conn.Close())

	store, err := Open(ctx, path)
	require.NoError(t, err)
	defer store.Close()
	upgraded, err := goose.NewProvider(goose.DialectSQLite3, store.conn, migrations)
	require.NoError(t, err)
	actualVersion, err = upgraded.GetDBVersion(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 24, actualVersion)
	statuses, err := upgraded.Status(ctx)
	require.NoError(t, err)
	var applied []int64
	for _, status := range statuses {
		if status.Source.Version > version && status.State == goose.StateApplied {
			applied = append(applied, status.Source.Version)
		}
	}
	require.Equal(t, wantMigrations, applied)

	state, err := store.LoadContext(ctx, topic)
	require.NoError(t, err)
	assert.Equal(t, conversation.ContextState{LastID: pending, ThroughID: id, Summary: summary}, state)
	gotSession, err := store.RoutingSessionID(ctx, topic)
	require.NoError(t, err)
	assert.Equal(t, session, gotSession)
	turns, err := store.OldestTurns(ctx, topic, 0, pending, 3)
	require.NoError(t, err)
	assert.Equal(t, []conversation.StoredTurn{
		{ID: id, User: "legacy question", Assistant: "legacy answer"},
		{ID: extracted, User: "already extracted", Assistant: "answer"},
		{ID: pending, User: "awaiting extraction", Assistant: "answer"},
	}, turns)
	memoryTurns, err := store.EpochTurns(ctx, wantEpoch, extracted, 3)
	require.NoError(t, err)
	assert.Equal(t, []conversation.StoredTurn{{ID: pending, User: "awaiting extraction", Assistant: "answer"}}, memoryTurns)
	assertBackground(store)

	scope := FeishuScope{AppID: "cli_fixture", UserOpenID: "ou_fixture", ChatID: "oc_fixture", ChatKind: "group"}
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	resolved, err := store.LoadFeishuScope(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, scope, resolved)
	assertBackground(store)
}

func TestDropFeishuMemoryIdentityPreservesProgress(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	require.NoError(t, privateFiles(path))
	conn, err := openWriter(path)
	require.NoError(t, err)
	defer conn.Close()
	migrations, err := fs.Sub(migrationFiles, "migrations")
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, 23)
	require.NoError(t, err)
	seed := func(query string, args ...any) {
		t.Helper()
		_, err := conn.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	seed(`INSERT INTO feishu_conversation_keys (id, app_id, user_open_id, chat_id, chat_kind, memory_identity, memory_cursor)
		VALUES (7, 'cli_fixture', 'ou_fixture', 'oc_fixture', 'p2p', lower(hex(randomblob(32))), 5)`)
	seed(`INSERT INTO context_epochs (id, chat_id, thread_id, base_through_id, owned_after_id, current_version, memory_version, summary, active)
		VALUES (5, 0, -7, 0, 0, 2, 1, '', 1)`)
	seed(`INSERT INTO feishu_daily_commits (epoch_id, day) VALUES (5, '2026-12-05')`)

	_, err = provider.Up(ctx)
	require.NoError(t, err)
	store := &Store{conn: conn, q: db.New(conn)}
	scope := FeishuScope{AppID: "cli_fixture", UserOpenID: "ou_fixture", ChatID: "oc_fixture", ChatKind: "p2p"}
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	require.Equal(t, conversation.Key{ThreadID: -7}, key)
	bound, err := store.BindFeishuEpochs(ctx, key, scope, func(_ context.Context, got FeishuScope) bool { return got == scope })
	require.NoError(t, err)
	cursor, err := bound.PendingCursor(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 5, cursor)
	epoch, err := bound.Epoch(ctx, 5)
	require.NoError(t, err)
	assert.EqualValues(t, 1, epoch.MemoryVersion)
	assert.EqualValues(t, 2, epoch.CurrentVersion)
	day, err := bound.DailyCommit(ctx, 5)
	require.NoError(t, err)
	assert.Equal(t, "2026-12-05", day)
	var legacyColumns int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('feishu_conversation_keys') WHERE name = 'memory_identity'`).Scan(&legacyColumns))
	assert.Zero(t, legacyColumns)
	_, err = provider.DownTo(ctx, 23)
	require.ErrorContains(t, err, "feishu_identity_downgrade_requires_backup")
	actualVersion, err := provider.GetDBVersion(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 24, actualVersion)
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
