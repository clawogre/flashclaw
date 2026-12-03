package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func checkContext(t *testing.T, s *Store, key conversation.Key, want conversation.ContextState) conversation.ContextState {
	t.Helper()
	got, err := s.LoadContext(t.Context(), key)
	if err != nil || got != want {
		t.Fatalf("context for %+v = %+v, err = %v, want %+v", key, got, err, want)
	}
	return got
}

func checkSave(t *testing.T, s *Store, key conversation.Key, expected conversation.ContextState, throughID int64, summary string, want bool) {
	t.Helper()
	saved, err := s.SaveCompaction(t.Context(), key, expected, throughID, summary)
	if err != nil || saved != want {
		t.Fatalf("save through %d from %+v = %v, err = %v, want %v", throughID, expected, saved, err, want)
	}
}

func checkPageIDs(t *testing.T, page func(context.Context, conversation.Key, int64, int64, int) ([]conversation.StoredTurn, error), key conversation.Key, afterID, lastID int64, limit int, want ...int64) {
	t.Helper()
	turns, err := page(t.Context(), key, afterID, lastID, limit)
	require.NoError(t, err, "load page")
	ids := make([]int64, 0, len(turns))
	for _, turn := range turns {
		ids = append(ids, turn.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("page (%d, %d] = %v, want %v", afterID, lastID, ids, want)
	}
}

func TestContextStoreUpgradeAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	key := conversation.Key{ChatID: -20, ThreadID: 1}

	t.Run("create migration one database", func(t *testing.T) {
		require.NoError(t, privateFiles(path))
		conn, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		defer conn.Close()
		migrations, err := fs.Sub(migrationFiles, "migrations")
		require.NoError(t, err)
		provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
		require.NoError(t, err)
		if _, err := provider.UpTo(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 15; i++ {
			if _, err := conn.ExecContext(t.Context(), "INSERT INTO turns (chat_id, thread_id, user_text, assistant_text) VALUES (?, ?, ?, ?)",
				key.ChatID, key.ThreadID, fmt.Sprintf("turn %d", i), "reply"); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("upgrade and compact a prefix", func(t *testing.T) {
		s := openTestStore(t, path)
		checkFirstMigrationAppliedOnce(t, s)
		snapshot := checkContext(t, s, key, conversation.ContextState{LastID: 15})
		turns, err := s.OldestTurns(t.Context(), key, snapshot.ThroughID, snapshot.LastID, 20)
		if err != nil || len(turns) != 15 {
			t.Fatalf("upgraded history has %d turns, err = %v", len(turns), err)
		}
		for i, turn := range turns {
			if turn.ID != int64(i+1) || turn.User != fmt.Sprintf("turn %d", i+1) || turn.Assistant != "reply" {
				t.Fatalf("upgraded turn %d = %+v", i, turn)
			}
		}
		checkSave(t, s, key, snapshot, 12, "first twelve turns", true)
	})

	t.Run("reopen and read active context", func(t *testing.T) {
		s := openTestStore(t, path)
		snapshot := checkContext(t, s, key, conversation.ContextState{ThroughID: 12, Summary: "first twelve turns", LastID: 15})
		checkPageIDs(t, s.OldestTurns, key, snapshot.ThroughID, snapshot.LastID, 10, 13, 14, 15)
		checkPageIDs(t, s.NewestTurns, key, 0, snapshot.LastID, 20, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1)
	})
}

func TestContextStoreScopedCompactionAndReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	s := openTestStore(t, path)
	writer := openTestStore(t, path)
	key := conversation.Key{ChatID: -20, ThreadID: 1}
	otherTopic := conversation.Key{ChatID: key.ChatID, ThreadID: 2}
	otherChat := conversation.Key{ChatID: -21, ThreadID: key.ThreadID}
	checkContext(t, s, key, conversation.ContextState{})
	for _, scope := range []conversation.Key{key, otherTopic, key, otherChat, key, otherTopic} {
		appendTestTurn(t, s, scope, conversation.Turn{User: "question", Assistant: "answer"})
	}
	topicState := checkContext(t, s, otherTopic, conversation.ContextState{LastID: 6})
	checkSave(t, s, otherTopic, topicState, 2, "other topic", true)
	chatState := checkContext(t, s, otherChat, conversation.ContextState{LastID: 4})
	checkSave(t, s, otherChat, chatState, 4, "other chat", true)

	snapshot := checkContext(t, s, key, conversation.ContextState{LastID: 5})
	appendTestTurn(t, writer, key, conversation.Turn{User: "after snapshot", Assistant: "still raw"})
	checkPageIDs(t, s.OldestTurns, key, 1, snapshot.LastID, 1, 3)
	checkPageIDs(t, s.OldestTurns, key, 3, snapshot.LastID, 1, 5)
	checkPageIDs(t, s.NewestTurns, key, 1, snapshot.LastID, 2, 5, 3)
	checkPageIDs(t, s.NewestTurns, key, 1, 4, 2, 3)
	checkPageIDs(t, s.NewestTurns, key, 0, 2, 2, 1)

	for _, read := range []func(context.Context, conversation.Key, int64, int64, int) ([]conversation.StoredTurn, error){s.OldestTurns, s.NewestTurns} {
		for _, limit := range []int{0, -1} {
			if _, err := read(t.Context(), key, 0, snapshot.LastID, limit); err == nil {
				t.Fatalf("page accepted limit %d", limit)
			}
		}
	}
	if saved, err := s.SaveCompaction(t.Context(), key, snapshot, 7, "past snapshot"); err == nil || saved {
		t.Fatalf("save past snapshot = %v, err = %v", saved, err)
	}
	if saved, err := s.SaveCompaction(t.Context(), key, snapshot, 3, " \n "); err == nil || saved {
		t.Fatalf("save empty summary = %v, err = %v", saved, err)
	}
	checkSave(t, s, key, snapshot, 4, "foreign boundary", false)
	checkSave(t, s, key, snapshot, 3, "prefix", true)
	checkSave(t, writer, key, snapshot, 5, "stale absent context", false)
	current := checkContext(t, s, key, conversation.ContextState{ThroughID: 3, Summary: "prefix", LastID: 7})
	checkPageIDs(t, s.OldestTurns, key, current.ThroughID, current.LastID, 10, 5, 7)

	wrongSummary := current
	wrongSummary.Summary = "different"
	checkSave(t, writer, key, wrongSummary, 5, "stale summary", false)
	wrongBoundary := current
	wrongBoundary.ThroughID = 1
	checkSave(t, writer, key, wrongBoundary, 5, "stale boundary", false)

	appendTestTurn(t, writer, otherTopic, conversation.Turn{User: "newest globally", Assistant: "out of scope"})
	require.NoError(t, writer.ResetContext(t.Context(), key))
	checkSave(t, s, key, current, 7, "stale after reset", false)
	reset := checkContext(t, s, key, conversation.ContextState{ThroughID: 7, LastID: 7})
	checkPageIDs(t, s.OldestTurns, key, reset.ThroughID, reset.LastID, 10)
	checkPageIDs(t, s.OldestTurns, key, 0, reset.LastID, 10, 1, 3, 5, 7)
	checkContext(t, s, otherTopic, conversation.ContextState{ThroughID: 2, Summary: "other topic", LastID: 8})
	checkContext(t, s, otherChat, conversation.ContextState{ThroughID: 4, Summary: "other chat", LastID: 4})
	appendTestTurn(t, s, key, conversation.Turn{User: "after reset", Assistant: "active"})
	active := checkContext(t, s, key, conversation.ContextState{ThroughID: 7, LastID: 9})
	checkPageIDs(t, s.OldestTurns, key, active.ThroughID, active.LastID, 10, 9)
	checkSave(t, s, key, active, 9, "new context", true)
}

func TestRoutingSessionIDLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db", "history.sqlite")
	ctx := t.Context()
	key := conversation.Key{ChatID: -20, ThreadID: 1}
	otherTopic := conversation.Key{ChatID: key.ChatID, ThreadID: 2}
	otherChat := conversation.Key{ChatID: -21, ThreadID: key.ThreadID}
	var original, topicID, chatID string
	read := func(t *testing.T, s *Store, key conversation.Key) string {
		t.Helper()
		id, err := s.RoutingSessionID(t.Context(), key)
		require.NoError(t, err)
		require.NotEmpty(t, id)
		return id
	}

	t.Run("initialize and compact", func(t *testing.T) {
		s := openTestStore(t, path)
		writer := openTestStore(t, path)
		type result struct {
			id  string
			err error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for _, store := range []*Store{s, writer} {
			go func() {
				<-start
				id, err := store.RoutingSessionID(ctx, key)
				results <- result{id, err}
			}()
		}
		close(start)
		first, second := <-results, <-results
		require.NoError(t, first.err)
		require.NoError(t, second.err)
		require.NotEmpty(t, first.id)
		require.Equal(t, first.id, second.id)
		original = first.id

		topicID = read(t, s, otherTopic)
		chatID = read(t, s, otherChat)
		require.NotEqual(t, original, topicID)
		require.NotEqual(t, original, chatID)
		require.NotEqual(t, topicID, chatID)
		appendTestTurn(t, s, key, conversation.Turn{User: "question", Assistant: "answer"})
		snapshot := checkContext(t, s, key, conversation.ContextState{LastID: 1})
		checkSave(t, s, key, snapshot, 1, "summary", true)
		require.Equal(t, original, read(t, s, key))
	})

	t.Run("reopen and reset", func(t *testing.T) {
		s := openTestStore(t, path)
		require.Equal(t, original, read(t, s, key))
		require.NoError(t, s.ResetContext(t.Context(), key))
		var saved string
		require.NoError(t, s.conn.QueryRowContext(t.Context(),
			"SELECT routing_session_id FROM conversation_contexts WHERE chat_id = ? AND thread_id = ?",
			key.ChatID, key.ThreadID).Scan(&saved))
		require.Empty(t, saved)
		require.NotEqual(t, original, read(t, s, key))
		require.Equal(t, topicID, read(t, s, otherTopic))
		require.Equal(t, chatID, read(t, s, otherChat))
	})
}
