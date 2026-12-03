package sqlite

import (
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

// Migration fixtures deliberately exercise schemas predating image_ids.
// Use the legacy columns there rather than assuming current generated queries
// can run on a database that the current binary has not yet upgraded.
func seedLegacyTurn(t *testing.T, store *Store, key conversation.Key, user, assistant string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, store.conn.QueryRowContext(t.Context(), `INSERT INTO turns (chat_id, thread_id, user_text, assistant_text)
VALUES (?, ?, ?, ?) RETURNING id`, key.ChatID, key.ThreadID, user, assistant).Scan(&id))
	return id
}

func readLegacyTurn(t *testing.T, store *Store, key conversation.Key, id int64) conversation.StoredTurn {
	t.Helper()
	turns := []conversation.StoredTurn{{ID: id}}
	row := store.conn.QueryRowContext(t.Context(), `SELECT user_text, assistant_text FROM turns WHERE id = ? AND chat_id = ? AND thread_id = ?`, id, key.ChatID, key.ThreadID)
	require.NoError(t, row.Scan(&turns[0].User, &turns[0].Assistant))
	require.NoError(t, attachToolRounds(t.Context(), store.q, key, turns))
	return turns[0]
}
