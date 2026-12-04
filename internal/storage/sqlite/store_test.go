package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path)
	require.NoError(t, err, "open store")
	t.Cleanup(func() {
		assert.NoError(t, s.Close(), "close store")
	})
	return s
}

func appendTestTurn(t *testing.T, s *Store, key conversation.Key, turn conversation.Turn) {
	t.Helper()
	id, err := s.BeginTurn(t.Context(), key, turn.User)
	require.NoError(t, err, "begin turn in %+v: %v", key, err)
	if turn.Assistant != "" {
		if err := s.FinishTurn(t.Context(), key, id, turn.Assistant); err != nil {
			t.Fatalf("finish turn in %+v: %v", key, err)
		}
	}
}

func checkNewestTurns(t *testing.T, s *Store, key conversation.Key, limit int, want ...conversation.Turn) {
	t.Helper()
	state, err := s.LoadContext(t.Context(), key)
	require.NoError(t, err, "load context for %+v: %v", key, err)
	rows, err := s.NewestTurns(t.Context(), key, state.ThroughID, state.LastID, limit)
	require.NoError(t, err, "newest turns for %+v: %v", key, err)
	got := make([]conversation.Turn, 0, len(rows))
	for _, row := range rows {
		got = append(got, row.Turn)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("newest %d for %+v = %+v, want %+v", limit, key, got, want)
	}
}

func checkFirstMigrationAppliedOnce(t *testing.T, s *Store) {
	t.Helper()
	var count int
	require.NoError(t, s.conn.QueryRowContext(t.Context(),
		"SELECT count(*) FROM goose_db_version WHERE version_id = 1 AND is_applied").Scan(&count), "read Goose version")
	require.Equal(t, 1, count, "applied Goose version 1 entries = %d, want 1", count)
}

func checkPrivateMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", filepath.Base(path), err)
	}
	if got := info.Mode(); got != want {
		t.Errorf("mode for %s = %v, want %v", filepath.Base(path), got, want)
	}
}

func TestStorePermissions(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode fs.FileMode
	}{
		{"existing readable parent", 0755},
		{"fresh parent", 0700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "db")
			if tc.mode == 0755 {
				require.NoError(t, os.Mkdir(dir, 0700))
				require.NoError(t, os.Chmod(dir, tc.mode))
			}
			path := filepath.Join(dir, "history.sqlite3")
			key := conversation.Key{ChatID: -1}
			turn := conversation.Turn{User: "test question", Assistant: "test reply"}

			t.Run("create and write", func(t *testing.T) {
				s := openTestStore(t, path)
				appendTestTurn(t, s, key, turn)
				checkPrivateMode(t, dir, fs.ModeDir|tc.mode)
				// SQLite can remove the WAL and SHM files when the store closes.
				for _, suffix := range []string{"", "-wal", "-shm"} {
					checkPrivateMode(t, path+suffix, 0600)
				}
			})
			t.Run("reopen", func(t *testing.T) {
				s := openTestStore(t, path)
				checkNewestTurns(t, s, key, 10, turn)
				checkPrivateMode(t, dir, fs.ModeDir|tc.mode)
				checkPrivateMode(t, path, 0600)
			})
		})
	}
}

func TestStoreRejectsUnsafeParent(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode fs.FileMode
	}{
		{"group writable", 0775},
		{"other writable", 0757},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "history.sqlite3")
			require.NoError(t, os.WriteFile(path, nil, 0600))
			require.NoError(t, os.Chmod(path, 0600))
			require.NoError(t, os.Chmod(dir, tc.mode))

			_, err := Open(t.Context(), path)
			require.ErrorContains(t, err, "must not be writable by group or others")
			checkPrivateMode(t, dir, fs.ModeDir|tc.mode)
			checkPrivateMode(t, path, 0600)
		})
	}

	t.Run("symlink", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "db")
		require.NoError(t, os.Symlink(t.TempDir(), dir))
		_, err := Open(t.Context(), filepath.Join(dir, "history.sqlite3"))
		require.ErrorContains(t, err, "database parent must be a real directory")
	})
	t.Run("regular file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "db")
		require.NoError(t, os.WriteFile(dir, nil, 0600))
		_, err := Open(t.Context(), filepath.Join(dir, "history.sqlite3"))
		require.ErrorContains(t, err, "prepare private database")
	})
}

func TestStoreRejectsUnsafeDatabaseFiles(t *testing.T) {
	for _, file := range []struct {
		name   string
		suffix string
	}{
		{"main", ""},
		{"wal", "-wal"},
		{"shm", "-shm"},
		{"journal", "-journal"},
	} {
		t.Run(file.name, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				setup func(*testing.T, string)
			}{
				{"group readable", func(t *testing.T, path string) {
					require.NoError(t, os.WriteFile(path, nil, 0600))
					require.NoError(t, os.Chmod(path, 0640))
				}},
				{"other readable", func(t *testing.T, path string) {
					require.NoError(t, os.WriteFile(path, nil, 0600))
					require.NoError(t, os.Chmod(path, 0604))
				}},
				{"symlink", func(t *testing.T, path string) {
					target := filepath.Join(t.TempDir(), "target")
					require.NoError(t, os.WriteFile(target, nil, 0600))
					require.NoError(t, os.Symlink(target, path))
				}},
				{"directory", func(t *testing.T, path string) {
					require.NoError(t, os.Mkdir(path, 0700))
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					require.NoError(t, os.Chmod(dir, 0755))
					path := filepath.Join(dir, "history.sqlite3")
					unsafePath := path + file.suffix
					tc.setup(t, unsafePath)

					_, err := Open(t.Context(), path)
					require.ErrorContains(t, err, fmt.Sprintf("database file %q must be private and regular", filepath.Base(unsafePath)))
				})
			}
		})
	}
}

func TestStoreMigrationPersistenceAndIsolation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "history.sqlite3")
	primary := conversation.Key{ChatID: -10001, ThreadID: 0}
	otherThread := conversation.Key{ChatID: primary.ChatID, ThreadID: 7}
	otherChat := conversation.Key{ChatID: -10002, ThreadID: primary.ThreadID}
	primaryTurns := []conversation.Turn{
		{User: "hello", Assistant: "welcome"},
		{User: "second", Assistant: "reply two"},
		{User: "after restart", Assistant: "reply three"},
	}
	threadTurn := conversation.Turn{User: "thread question", Assistant: "thread reply"}
	chatTurn := conversation.Turn{User: "chat question", Assistant: "chat reply"}

	t.Run("fresh database", func(t *testing.T) {
		s := openTestStore(t, path)
		checkFirstMigrationAppliedOnce(t, s)
		checkNewestTurns(t, s, primary, 10)
		appendTestTurn(t, s, primary, primaryTurns[0])
		appendTestTurn(t, s, otherThread, threadTurn)
		appendTestTurn(t, s, otherChat, chatTurn)
		appendTestTurn(t, s, primary, primaryTurns[1])
		checkNewestTurns(t, s, primary, 10, primaryTurns[1], primaryTurns[0])
		checkNewestTurns(t, s, primary, 1, primaryTurns[1])

		var journalMode string
		require.NoError(t, s.conn.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&journalMode), "read journal mode")
		assert.Equal(t, "wal", journalMode, "journal mode = %q, want wal", journalMode)
		// WAL sidecars can disappear on close, so check them after writes while open.
		checkPrivateMode(t, dir, fs.ModeDir|0700)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			checkPrivateMode(t, path+suffix, 0600)
		}
	})

	t.Run("reopened database", func(t *testing.T) {
		s := openTestStore(t, path)
		checkFirstMigrationAppliedOnce(t, s)
		checkNewestTurns(t, s, primary, 10, primaryTurns[1], primaryTurns[0])
		checkNewestTurns(t, s, otherThread, 10, threadTurn)
		checkNewestTurns(t, s, otherChat, 10, chatTurn)
		checkNewestTurns(t, s, conversation.Key{ChatID: otherChat.ChatID, ThreadID: otherThread.ThreadID}, 10)
		appendTestTurn(t, s, primary, primaryTurns[2])
		checkNewestTurns(t, s, primary, 10, primaryTurns[2], primaryTurns[1], primaryTurns[0])
	})
}

func TestTurnWritesRequireScopedUnfinishedRow(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx := t.Context()
	key := conversation.Key{ChatID: -20, ThreadID: 5}
	id, err := s.BeginTurn(ctx, key, "initial")
	require.NoError(t, err)
	checkContext(t, s, key, conversation.ContextState{LastID: id})
	checkNewestTurns(t, s, key, 10, conversation.Turn{User: "initial"})

	for _, target := range []struct {
		key conversation.Key
		id  int64
	}{
		{conversation.Key{ChatID: key.ChatID, ThreadID: 6}, id},
		{conversation.Key{ChatID: -21, ThreadID: key.ThreadID}, id},
		{key, id + 1},
	} {
		require.Error(t, s.AddTurnInputs(ctx, target.key, target.id, "other input"), "appended to an unmatched turn at %+v", target)
		require.Error(t, s.FinishTurn(ctx, target.key, target.id, "other answer"), "finished an unmatched turn at %+v", target)
	}
	require.Error(t, s.FinishTurn(ctx, key, id, " \t "), "finished turn with a blank reply")
	for _, batch := range []string{"one\n\ntwo", "three"} {
		require.NoError(t, s.AddTurnInputs(ctx, key, id, batch))
	}
	turn := conversation.Turn{User: "initial\n\none\n\ntwo\n\nthree"}
	checkNewestTurns(t, s, key, 10, turn)
	require.NoError(t, s.FinishTurn(ctx, key, id, "answer"))
	require.Error(t, s.AddTurnInputs(ctx, key, id, "late input"), "appended to completed turn")
	require.Error(t, s.FinishTurn(ctx, key, id, "replacement"), "overwrote completed answer")
	checkContext(t, s, key, conversation.ContextState{LastID: id})
	turn.Assistant = "answer"
	checkNewestTurns(t, s, key, 10, turn)
}

// pageQueryRecorder forwards the generated sqlc query to SQLite and records
// the actual SQL and bindings for EXPLAIN, so the plan check cannot drift.
type pageQueryRecorder struct {
	*sql.DB
	query string
	args  []any
}

func (r *pageQueryRecorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.query, r.args = query, slices.Clone(args)
	return r.DB.QueryContext(ctx, query, args...)
}

func TestStorePagesUseConversationIndex(t *testing.T) {
	s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	const (
		rowCount    = 100_000
		sparseEvery = 5_000
		lastSparse  = 90_000
		limit       = 10
	)
	key := conversation.Key{ChatID: -10001, ThreadID: 7}
	// Seed interleaved IDs in bulk, with rows matching only one or neither key
	// field as distractors. Only 18 rows match both fields, none in the last 10k.
	res, err := s.conn.ExecContext(t.Context(), `
WITH RECURSIVE seq(n) AS (
    SELECT 1
    UNION ALL SELECT n + 1 FROM seq WHERE n < ?1
)
INSERT INTO turns (id, chat_id, thread_id, user_text, assistant_text)
SELECT n,
       CASE WHEN sparse OR n % 3 = 0 THEN ?4 ELSE ?4 - 1 END,
       CASE WHEN sparse OR n % 3 = 1 THEN ?5 ELSE ?5 + 1 END,
       'user ' || n, 'assistant ' || n
FROM (SELECT n, n <= ?2 AND n % ?3 = 0 AS sparse FROM seq)
ORDER BY n
`, rowCount, lastSparse, sparseEvery, key.ChatID, key.ThreadID)
	require.NoError(t, err, "seed synthetic turns")
	if n, err := res.RowsAffected(); err != nil || n != rowCount {
		t.Fatalf("seeded rows = %d, err = %v, want %d rows", n, err, rowCount)
	}

	recorder := &pageQueryRecorder{DB: s.conn}
	queries := db.New(recorder)
	bounds := db.ListOldestTurnsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AfterID: 10_000, ThroughID: 85_000, TurnLimit: limit}
	for _, page := range []struct {
		name    string
		read    func(context.Context, conversation.Key, int64, int64, int) ([]conversation.StoredTurn, error)
		firstID int64
		step    int64
	}{
		{"oldest", s.OldestTurns, 15_000, sparseEvery},
		{"newest", s.NewestTurns, 85_000, -sparseEvery},
	} {
		t.Run(page.name, func(t *testing.T) {
			turns, err := page.read(t.Context(), key, bounds.AfterID, bounds.ThroughID, limit)
			if err != nil || len(turns) != limit {
				t.Fatalf("page length = %d, err = %v, want %d", len(turns), err, limit)
			}
			for i, turn := range turns {
				id := page.firstID + int64(i)*page.step
				if turn.ID != id || turn.User != fmt.Sprintf("user %d", id) || turn.Assistant != fmt.Sprintf("assistant %d", id) {
					t.Fatalf("turn %d = %+v, want row %d", i, turn, id)
				}
			}
			// Inspect the generated query used inside the store's read transaction.
			if page.step > 0 {
				_, err = queries.ListOldestTurns(t.Context(), bounds)
			} else {
				_, err = queries.ListNewestTurns(t.Context(), db.ListNewestTurnsParams(bounds))
			}
			require.NoError(t, err)
			checkPagePlan(t, recorder)
		})
	}
}

func checkPagePlan(t *testing.T, recorder *pageQueryRecorder) {
	t.Helper()
	require.NotEqual(t, "", recorder.query, "page read did not issue the sqlc query")
	rows, err := recorder.DB.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+recorder.query, recorder.args...)
	require.NoError(t, err, "explain page query")
	defer rows.Close()

	var details []string
	var indexedSearch bool
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail), "read query plan")
		details = append(details, detail)
		upper := strings.ToUpper(detail)
		if strings.Contains(upper, "SCAN ") || strings.Contains(upper, "TEMP B-TREE") {
			t.Errorf("unexpected scan or temp sort: %s", detail)
		}
		if strings.HasPrefix(upper, "SEARCH TURNS USING ") &&
			strings.Contains(upper, " INDEX TURNS_BY_CONVERSATION (CHAT_ID=? AND THREAD_ID=? AND ID>? AND ID<?)") {
			indexedSearch = true
		}
	}
	require.NoError(t, rows.Err(), "read query plan")
	require.True(t, indexedSearch, "expected indexed search on both conversation keys and ID bounds, plan = %v", details)
	t.Logf("page query plan: %v", details)
}
