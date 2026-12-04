package sqlite

import (
	"database/sql"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func TestShellJobsMigrationUpDownUp(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	require.NoError(t, privateFiles(path))
	conn, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer conn.Close()
	migrations := fstest.MapFS{
		"00003_background_tasks.sql": {Data: []byte(`-- +goose Up
CREATE TABLE background_tasks (id INTEGER PRIMARY KEY, description TEXT NOT NULL);
INSERT INTO background_tasks VALUES (1, 'legacy row');
`)},
	}
	files, err := fs.ReadDir(migrationFiles, "migrations")
	require.NoError(t, err)
	for _, file := range files {
		body, err := migrationFiles.ReadFile("migrations/" + file.Name())
		require.NoError(t, err)
		migrations[file.Name()] = &fstest.MapFile{Data: body}
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	require.NoError(t, err)
	if _, err := provider.UpTo(ctx, 5); err != nil {
		t.Fatal(err)
	}
	s := &Store{conn: conn, q: db.New(conn)}
	key := conversation.Key{ChatID: 100, ThreadID: 42}
	const user, answer, summary = "existing input", "existing reply", "existing summary"
	id := seedLegacyTurn(t, s, key, user, "")
	round, err := s.SaveToolRound(ctx, key, id, "", []conversation.ToolCall{{ID: "call", Name: "read_file", Arguments: "{}"}})
	require.NoError(t, err)
	require.NoError(t, s.SaveToolResult(ctx, key, id, round, 0, "existing result"))
	require.NoError(t, s.FinishTurn(ctx, key, id, answer))
	checkSave(t, s, key, conversation.ContextState{LastID: id}, id, summary, true)
	now := time.Unix(2000, 0)
	expiresAt := now.Add(time.Hour)
	timer := conversation.Ticker{Name: "poll", Description: "Check a fixture", IntervalMinutes: 5, ExpiresAt: &expiresAt, NextAt: now}
	// Seed using the version 5 schema.
	schedule := timer
	schedule.NextAt = now.Add(5 * time.Minute)
	require.NoError(t, s.SetTicker(ctx, key, schedule))
	_, err = conn.ExecContext(ctx, `INSERT INTO session_ticker_events
		(chat_id, thread_id, name, description, scheduled_at) VALUES (?, ?, ?, ?, ?)`,
		key.ChatID, key.ThreadID, timer.Name, timer.Description, now.UnixNano())
	require.NoError(t, err)
	checkEarlierData := func(t *testing.T) {
		t.Helper()
		checkContext(t, s, key, conversation.ContextState{ThroughID: id, Summary: summary, LastID: id})
		turn := readLegacyTurn(t, s, key, id)
		if turn.User != user || turn.Assistant != answer || len(turn.ToolRounds) != 1 || len(turn.ToolRounds[0].Calls) != 1 ||
			turn.ToolRounds[0].Calls[0].HistoryResult() != "existing result" {
			t.Fatalf("earlier turn = %+v", turn)
		}
		timers, err := s.ListTickers(ctx, key, now)
		if err != nil || len(timers) != 1 || timers[0].Name != timer.Name || !timers[0].NextAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("earlier timers = %+v, %v", timers, err)
		}
		if pending, err := s.HasPendingTickerEvents(ctx, key); err != nil || !pending {
			t.Fatalf("earlier event pending = %v, %v", pending, err)
		}
		var legacy string
		if err := conn.QueryRowContext(ctx, "SELECT description FROM background_tasks WHERE id = 1").Scan(&legacy); err != nil || legacy != "legacy row" {
			t.Fatalf("version 3 row = %q, %v", legacy, err)
		}
	}
	for _, name := range []string{"up", "down", "up again"} {
		t.Run(name, func(t *testing.T) {
			if name == "down" {
				if _, err := provider.Down(ctx); err != nil {
					t.Fatal(err)
				}
				version, err := provider.GetDBVersion(ctx)
				if err != nil || version != 5 {
					t.Fatalf("version after down = %d, %v", version, err)
				}
				var count int
				if err := conn.QueryRowContext(ctx, `SELECT
    (SELECT count(*) FROM sqlite_schema WHERE name LIKE 'shell_jobs%') +
    (SELECT count(*) FROM pragma_table_info('conversation_contexts') WHERE name = 'shell_generation')`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("shell job schema after down = %d, %v", count, err)
				}
			} else {
				applied, err := provider.UpTo(ctx, 6)
				if err != nil || len(applied) != 1 || applied[0].Source.Version != 6 {
					t.Fatalf("applied = %v, %v", applied, err)
				}
				generation, err := s.ShellGeneration(ctx, key)
				if err != nil || generation != 0 {
					t.Fatalf("earlier session generation = %d, %v", generation, err)
				}
				scope := conversation.ShellJobScope{Key: key, Generation: generation}
				_, err = conn.ExecContext(ctx, "INSERT INTO shell_jobs (id, chat_id, thread_id, generation) VALUES (?, ?, ?, ?)",
					"new fixture", key.ChatID, key.ThreadID, generation)
				require.NoError(t, err)
				code := 0
				job := conversation.ShellJob{ID: "new fixture", State: conversation.ShellExited, ExitCode: &code,
					ShellJobOutput: conversation.ShellJobOutput{Stdout: "fixture\x00\xff"}}
				require.NoError(t, s.SaveShellJob(ctx, scope, job))
				var state conversation.ShellJobState
				var exitCode int
				var stdout []byte
				require.NoError(t, conn.QueryRowContext(ctx, "SELECT state, exit_code, stdout FROM shell_jobs WHERE id = ?", job.ID).Scan(&state, &exitCode, &stdout))
				require.Equal(t, job.State, state)
				require.Equal(t, code, exitCode)
				require.Equal(t, job.Stdout, string(stdout))
			}
			checkEarlierData(t)
		})
	}
}

func TestShellJobsSessionScope(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx := t.Context()
	key := conversation.Key{ChatID: -10, ThreadID: 42}
	scope := conversation.ShellJobScope{Key: key}
	const id = "job"
	if created, err := s.CreateShellJob(ctx, scope, id, ""); err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	turnID, err := s.BeginTurn(ctx, key, "user")
	require.NoError(t, err)
	checkSave(t, s, key, conversation.ContextState{LastID: turnID}, turnID, "summary", true)
	if _, err := s.ReadShellJob(ctx, scope, id); err != nil {
		t.Fatalf("compaction invalidated the job: %v", err)
	}

	for _, other := range []conversation.ShellJobScope{
		{Key: conversation.Key{ChatID: -11, ThreadID: key.ThreadID}},
		{Key: conversation.Key{ChatID: key.ChatID, ThreadID: key.ThreadID + 1}},
		{Key: key, Generation: 1},
	} {
		if _, err := s.ReadShellJob(ctx, other, id); !errors.Is(err, conversation.ErrShellJobNotFound) {
			t.Fatalf("scope %+v could query: %v", other, err)
		}
	}
	require.NoError(t, s.ResetContext(ctx, key))
	if created, err := s.CreateShellJob(ctx, scope, "stale", ""); err != nil || created {
		t.Fatalf("stale session create = %v, %v", created, err)
	}
	if _, err := s.ReadShellJob(ctx, scope, id); !errors.Is(err, conversation.ErrShellJobNotFound) {
		t.Fatalf("stale session could query: %v", err)
	}
	require.NoError(t, s.SaveShellJob(ctx, scope, conversation.ShellJob{ID: id, State: conversation.ShellInterruptedReset}), "finalize old job after reset")
	require.Error(t, s.SaveShellJob(ctx, scope, conversation.ShellJob{ID: id, State: conversation.ShellRunning}), "late output write overwrote terminal state")
	require.NoError(t, s.ResetContext(ctx, key))
	if generation, err := s.ShellGeneration(ctx, key); err != nil || generation != 2 {
		t.Fatalf("second reset without a new turn = %d, %v", generation, err)
	}
	if generation, err := s.ShellGeneration(ctx, conversation.Key{ChatID: key.ChatID, ThreadID: 1}); err != nil || generation != 0 {
		t.Fatalf("generation for other topic = %d, %v", generation, err)
	}
}
