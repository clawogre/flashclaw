package sqlite

import (
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

// Migration fixtures deliberately exercise schemas predating has_initial_image.
// Use the legacy columns there rather than assuming current generated queries
// can run on a database that the current binary has not yet upgraded.
func seedLegacyTurn(t *testing.T, store *Store, key conversation.Key, user, assistant string) int64 {
	t.Helper()
	var id int64
	if err := store.conn.QueryRowContext(t.Context(), `INSERT INTO turns (chat_id, thread_id, user_text, assistant_text)
VALUES (?, ?, ?, ?) RETURNING id`, key.ChatID, key.ThreadID, user, assistant).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func readLegacyTurn(t *testing.T, store *Store, key conversation.Key, id int64) conversation.StoredTurn {
	t.Helper()
	turns := []conversation.StoredTurn{{ID: id}}
	row := store.conn.QueryRowContext(t.Context(), `SELECT user_text, assistant_text FROM turns WHERE id = ? AND chat_id = ? AND thread_id = ?`, id, key.ChatID, key.ThreadID)
	if err := row.Scan(&turns[0].User, &turns[0].Assistant); err != nil {
		t.Fatal(err)
	}
	if err := attachToolRounds(t.Context(), store.q, key, turns); err != nil {
		t.Fatal(err)
	}
	return turns[0]
}
