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

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

func appendTestTurn(t *testing.T, s *Store, key conversation.Key, turn conversation.Turn) {
	t.Helper()
	if err := s.Append(t.Context(), key, turn); err != nil {
		t.Fatalf("append to %+v: %v", key, err)
	}
}

func checkRecent(t *testing.T, s *Store, key conversation.Key, limit int, want []conversation.Turn) {
	t.Helper()
	got, err := s.Recent(t.Context(), key, limit)
	if err != nil {
		t.Fatalf("recent turns for %+v: %v", key, err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("recent %d for %+v = %+v, want %+v", limit, key, got, want)
	}
}

func checkFirstMigrationAppliedOnce(t *testing.T, s *Store) {
	t.Helper()
	var count int
	if err := s.conn.QueryRowContext(t.Context(),
		"SELECT count(*) FROM goose_db_version WHERE version_id = 1 AND is_applied").Scan(&count); err != nil {
		t.Fatalf("read Goose version: %v", err)
	}
	if count != 1 {
		t.Fatalf("applied Goose version 1 entries = %d, want 1", count)
	}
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
		checkRecent(t, s, primary, 10, nil)
		appendTestTurn(t, s, primary, primaryTurns[0])
		appendTestTurn(t, s, otherThread, threadTurn)
		appendTestTurn(t, s, otherChat, chatTurn)
		appendTestTurn(t, s, primary, primaryTurns[1])
		checkRecent(t, s, primary, 10, primaryTurns[:2])
		checkRecent(t, s, primary, 1, primaryTurns[1:2])

		var journalMode string
		if err := s.conn.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("read journal mode: %v", err)
		}
		if journalMode != "wal" {
			t.Errorf("journal mode = %q, want wal", journalMode)
		}
		// WAL sidecars can disappear on close, so check them after writes while open.
		checkPrivateMode(t, dir, fs.ModeDir|0700)
		for _, suffix := range []string{"", "-wal", "-shm"} {
			checkPrivateMode(t, path+suffix, 0600)
		}
	})

	t.Run("reopened database", func(t *testing.T) {
		s := openTestStore(t, path)
		checkFirstMigrationAppliedOnce(t, s)
		checkRecent(t, s, primary, 10, primaryTurns[:2])
		checkRecent(t, s, otherThread, 10, []conversation.Turn{threadTurn})
		checkRecent(t, s, otherChat, 10, []conversation.Turn{chatTurn})
		checkRecent(t, s, conversation.Key{ChatID: otherChat.ChatID, ThreadID: otherThread.ThreadID}, 10, nil)
		appendTestTurn(t, s, primary, primaryTurns[2])
		checkRecent(t, s, primary, 10, primaryTurns)
	})
}

// recentQueryRecorder forwards the generated sqlc query to SQLite and records
// the actual SQL and bindings for EXPLAIN, so the plan check cannot drift.
type recentQueryRecorder struct {
	*sql.DB
	query string
	args  []any
}

func (r *recentQueryRecorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.query, r.args = query, slices.Clone(args)
	return r.DB.QueryContext(ctx, query, args...)
}

func TestStoreRecentUsesConversationIndex(t *testing.T) {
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
	if err != nil {
		t.Fatalf("seed synthetic turns: %v", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != rowCount {
		t.Fatalf("seeded rows = %d, err = %v, want %d rows", n, err, rowCount)
	}

	recorder := &recentQueryRecorder{DB: s.conn}
	s.q = db.New(recorder)
	want := make([]conversation.Turn, 0, limit)
	for id := lastSparse - (limit-1)*sparseEvery; id <= lastSparse; id += sparseEvery {
		want = append(want, conversation.Turn{
			User: fmt.Sprintf("user %d", id), Assistant: fmt.Sprintf("assistant %d", id),
		})
	}
	checkRecent(t, s, key, limit, want)

	if recorder.query == "" {
		t.Fatal("Store.Recent did not issue the sqlc query")
	}
	rows, err := s.conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+recorder.query, recorder.args...)
	if err != nil {
		t.Fatalf("explain recent query: %v", err)
	}
	defer rows.Close()

	var details []string
	var indexedSearch bool
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("read query plan: %v", err)
		}
		details = append(details, detail)
		upper := strings.ToUpper(detail)
		if strings.Contains(upper, "SCAN ") || strings.Contains(upper, "TEMP B-TREE") {
			t.Errorf("unexpected scan or temp sort: %s", detail)
		}
		if strings.HasPrefix(upper, "SEARCH TURNS USING ") &&
			strings.Contains(upper, " INDEX TURNS_BY_CONVERSATION (CHAT_ID=? AND THREAD_ID=?)") {
			indexedSearch = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query plan: %v", err)
	}
	if !indexedSearch {
		t.Fatalf("expected indexed search on both conversation keys, plan = %v", details)
	}
	t.Logf("recent query plan: %v", details)
}
