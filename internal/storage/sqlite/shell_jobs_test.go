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

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func TestShellJobsMigrationUpDownUp(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	if err := privateFiles(path); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	migrations := fstest.MapFS{
		"00003_background_tasks.sql": {Data: []byte(`-- +goose Up
CREATE TABLE background_tasks (id INTEGER PRIMARY KEY, description TEXT NOT NULL);
INSERT INTO background_tasks VALUES (1, 'legacy row');
`)},
	}
	files, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		body, err := migrationFiles.ReadFile("migrations/" + file.Name())
		if err != nil {
			t.Fatal(err)
		}
		migrations[file.Name()] = &fstest.MapFile{Data: body}
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 5); err != nil {
		t.Fatal(err)
	}
	s := &Store{conn: conn, q: db.New(conn)}
	key := conversation.Key{ChatID: 100, ThreadID: 42}
	const user, answer, summary = "existing input", "existing reply", "existing summary"
	id, err := s.BeginTurn(ctx, key, user)
	if err != nil {
		t.Fatal(err)
	}
	round, err := s.SaveToolRound(ctx, key, id, "", []conversation.ToolCall{{ID: "call", Name: "read_file", Arguments: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveToolResult(ctx, key, id, round, 0, "existing result"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTurn(ctx, key, id, answer); err != nil {
		t.Fatal(err)
	}
	checkSave(t, s, key, conversation.ContextState{LastID: id}, id, summary, true)
	now := time.Unix(2000, 0)
	timer := conversation.Ticker{Name: "poll", Description: "Check a fixture", IntervalMinutes: 5, ExpiresAt: now.Add(time.Hour), NextAt: now}
	if err := s.SetTicker(ctx, key, timer); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FireTickers(ctx, key.ChatID, now, 1); err != nil || n != 1 {
		t.Fatalf("seed timer event: %d, %v", n, err)
	}
	checkEarlierData := func(t *testing.T) {
		t.Helper()
		checkContext(t, s, key, conversation.ContextState{ThroughID: id, Summary: summary, LastID: id})
		turns, err := s.OldestTurns(ctx, key, 0, id, 1)
		if err != nil || len(turns) != 1 || turns[0].User != user || turns[0].Assistant != answer ||
			len(turns[0].ToolRounds) != 1 || len(turns[0].ToolRounds[0].Calls) != 1 ||
			turns[0].ToolRounds[0].Calls[0].HistoryResult() != "existing result" {
			t.Fatalf("earlier turns = %+v, %v", turns, err)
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
				if created, err := s.CreateShellJob(ctx, scope, "new fixture"); err != nil || !created {
					t.Fatalf("new table create = %v, %v", created, err)
				}
				code := 0
				job := conversation.ShellJob{ID: "new fixture", State: conversation.ShellExited, ExitCode: &code,
					ShellJobOutput: conversation.ShellJobOutput{Stdout: "fixture\x00\xff"}}
				if err := s.SaveShellJob(ctx, scope, job); err != nil {
					t.Fatal(err)
				}
				got, err := s.ReadShellJob(ctx, scope, job.ID)
				if err != nil || got.State != job.State || got.ExitCode == nil || *got.ExitCode != code || got.ShellJobOutput != job.ShellJobOutput {
					t.Fatalf("new table status = %+v, %v", got, err)
				}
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
	if created, err := s.CreateShellJob(ctx, scope, id); err != nil || !created {
		t.Fatalf("create = %v, %v", created, err)
	}
	turnID, err := s.BeginTurn(ctx, key, "user")
	if err != nil {
		t.Fatal(err)
	}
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
	if err := s.ResetContext(ctx, key); err != nil {
		t.Fatal(err)
	}
	if created, err := s.CreateShellJob(ctx, scope, "stale"); err != nil || created {
		t.Fatalf("stale session create = %v, %v", created, err)
	}
	if _, err := s.ReadShellJob(ctx, scope, id); !errors.Is(err, conversation.ErrShellJobNotFound) {
		t.Fatalf("stale session could query: %v", err)
	}
	if err := s.SaveShellJob(ctx, scope, conversation.ShellJob{ID: id, State: conversation.ShellInterruptedReset}); err != nil {
		t.Fatalf("finalize old job after reset: %v", err)
	}
	if err := s.SaveShellJob(ctx, scope, conversation.ShellJob{ID: id, State: conversation.ShellRunning}); err == nil {
		t.Fatal("late output write overwrote terminal state")
	}
	if err := s.ResetContext(ctx, key); err != nil {
		t.Fatal(err)
	}
	if generation, err := s.ShellGeneration(ctx, key); err != nil || generation != 2 {
		t.Fatalf("second reset without a new turn = %d, %v", generation, err)
	}
	if generation, err := s.ShellGeneration(ctx, conversation.Key{ChatID: key.ChatID, ThreadID: 1}); err != nil || generation != 0 {
		t.Fatalf("generation for other topic = %d, %v", generation, err)
	}
}
