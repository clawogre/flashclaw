-- name: InsertTurn :exec
INSERT INTO turns (chat_id, thread_id, user_text, assistant_text)
VALUES (?, ?, ?, ?);

-- name: ListRecentTurns :many
SELECT user_text, assistant_text
FROM turns
WHERE chat_id = ? AND thread_id = ?
ORDER BY id DESC
LIMIT sqlc.arg(turn_limit);
