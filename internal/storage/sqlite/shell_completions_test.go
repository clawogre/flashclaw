package sqlite

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/pressly/goose/v3"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func TestShellCompletionsMigrationUpDownUp(t *testing.T) {
	ctx := t.Context()
	conn, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 6); err != nil {
		t.Fatal(err)
	}
	s := &Store{conn: conn, q: db.New(conn)}
	key := conversation.Key{ChatID: -10, ThreadID: 42}
	if err := s.q.ResetContext(ctx, db.ResetContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}); err != nil {
		t.Fatal(err)
	}
	scope := conversation.ShellJobScope{Key: key, Generation: 1}
	code := 21
	legacy := conversation.ShellJob{
		ID: "before migration", State: conversation.ShellExited, ExitCode: &code,
		ShellJobOutput: conversation.ShellJobOutput{Stdout: "fixture\x00\xff", Stderr: "stderr", Truncated: true},
	}
	createCompletionJob(t, s, scope, legacy.ID)
	if err := s.SaveShellJob(ctx, scope, legacy); err != nil {
		t.Fatal(err)
	}
	after := legacy
	after.ID = "after migration"
	for _, step := range []string{"up", "down", "up again"} {
		t.Run(step, func(t *testing.T) {
			if step == "down" {
				if _, err := provider.DownTo(ctx, 6); err != nil {
					t.Fatal(err)
				}
				var count int
				if err := conn.QueryRowContext(ctx, `SELECT
	(SELECT count(*) FROM pragma_table_info('shell_jobs') WHERE name = 'completion_pending') +
	(SELECT count(*) FROM sqlite_schema WHERE name = 'shell_jobs_pending_completions')`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("completion schema after down = %d, %v", count, err)
				}
			} else {
				applied, err := provider.UpTo(ctx, 7)
				if err != nil || len(applied) != 1 || applied[0].Source.Version != 7 {
					t.Fatalf("applied = %v, %v", applied, err)
				}
				if threads, err := s.PendingShellCompletionTopics(ctx, key.ChatID, 1); err != nil || len(threads) != 0 {
					t.Fatalf("migration queued historical exits: %v, %v", threads, err)
				}
				if step == "up" {
					createCompletionJob(t, s, scope, after.ID)
					if queued, err := s.RecordShellExit(ctx, scope, after); err != nil || !queued {
						t.Fatalf("queue post-migration exit = %v, %v", queued, err)
					}
				}
			}
			if gen, err := s.ShellGeneration(ctx, key); err != nil || gen != scope.Generation {
				t.Fatalf("session generation = %d, %v", gen, err)
			}
			for _, want := range []conversation.ShellJob{legacy, after} {
				if got, err := s.ReadShellJob(ctx, scope, want.ID); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("job %q = %+v, %v", want.ID, got, err)
				}
			}
		})
	}
}

func TestShellCompletionClaims(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx := t.Context()
	scope := conversation.ShellJobScope{Key: conversation.Key{ChatID: -10, ThreadID: 42}}
	otherTopic := conversation.ShellJobScope{Key: conversation.Key{ChatID: -10, ThreadID: 43}}
	otherChat := conversation.ShellJobScope{Key: conversation.Key{ChatID: -11, ThreadID: 42}}
	record := func(scope conversation.ShellJobScope, id string, code int, wantPending bool) {
		t.Helper()
		r := conversation.ShellJob{ID: id, State: conversation.ShellExited, ExitCode: &code, ShellJobOutput: conversation.ShellJobOutput{Stdout: "fixture"}}
		if pending, err := s.RecordShellExit(ctx, scope, r); err != nil || pending != wantPending {
			t.Fatalf("record %q = %v, %v", id, pending, err)
		}
	}
	check := func(scope conversation.ShellJobScope, limit int, want ...conversation.ShellCompletion) {
		t.Helper()
		events, err := s.TakeShellCompletions(ctx, scope, limit)
		if err != nil || len(events) != len(want) || len(want) != 0 && !reflect.DeepEqual(events, want) {
			t.Fatalf("claim %+v = %v, %v, want %v", scope, events, err, want)
		}
	}
	for _, id := range []string{"A", "B", "exits-after-reset", "queued-before-reset", "ordinary-save", "launch-failure"} {
		createCompletionJob(t, s, scope, id)
	}
	createCompletionJob(t, s, otherTopic, "other topic")
	record(otherTopic, "other topic", 3, true)
	createCompletionJob(t, s, otherChat, "other chat")
	record(otherChat, "other chat", 4, true)
	record(scope, "A", 0, true)
	record(scope, "B", 7, true)
	if threads, err := s.PendingShellCompletionTopics(ctx, scope.ChatID, 1); err != nil || !reflect.DeepEqual(threads, []int{scope.ThreadID}) {
		t.Fatalf("bounded recovery = %v, %v", threads, err)
	}
	code := 6
	for _, job := range []conversation.ShellJob{
		{ID: "ordinary-save", State: conversation.ShellExited, ExitCode: &code},
		{ID: "launch-failure", State: conversation.ShellLaunchFailed},
	} {
		if err := s.SaveShellJob(ctx, scope, job); err != nil {
			t.Fatal(err)
		}
	}
	check(scope, 1, conversation.ShellCompletion{ID: "A", State: conversation.ShellExited, ExitCode: 0})

	var claims sync.WaitGroup
	taken := make(chan conversation.ShellCompletion, 2)
	for range 2 {
		claims.Go(func() {
			events, err := s.TakeShellCompletions(ctx, scope, 1)
			if err != nil {
				t.Error(err)
			}
			for _, e := range events {
				taken <- e
			}
		})
	}
	claims.Wait()
	close(taken)
	if got, ok := <-taken; !ok || got != (conversation.ShellCompletion{ID: "B", State: conversation.ShellExited, ExitCode: 7}) || len(taken) != 0 {
		t.Fatalf("concurrent claim = %+v, remaining = %d", got, len(taken))
	}
	if pending, err := s.RecordShellExit(ctx, scope, conversation.ShellJob{ID: "B", State: conversation.ShellExited, ExitCode: &code}); err == nil || pending {
		t.Fatalf("repeat exit write = %v, %v", pending, err)
	}
	check(scope, 8)
	record(scope, "queued-before-reset", 23, true)
	if err := s.ResetContext(ctx, scope.Key); err != nil {
		t.Fatal(err)
	}
	record(scope, "exits-after-reset", 24, false)
	var pending int
	if err := s.conn.QueryRowContext(ctx, "SELECT count(*) FROM shell_jobs WHERE chat_id = ? AND thread_id = ? AND completion_pending = 1", scope.ChatID, scope.ThreadID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("reset left %d old pending rows, %v", pending, err)
	}
	check(scope, 8)
	next := scope
	next.Generation++
	check(next, 8)
	check(otherTopic, 1, conversation.ShellCompletion{ID: "other topic", State: conversation.ShellExited, ExitCode: 3})
	check(otherChat, 1, conversation.ShellCompletion{ID: "other chat", State: conversation.ShellExited, ExitCode: 4})
}

func createCompletionJob(t *testing.T, s *Store, scope conversation.ShellJobScope, id string) {
	t.Helper()
	if created, err := s.CreateShellJob(t.Context(), scope, id); err != nil || !created {
		t.Fatalf("create %q = %v, %v", id, created, err)
	}
}
