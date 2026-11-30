-- name: InsertTurn :exec
INSERT INTO turns (chat_id, thread_id, user_text, assistant_text)
VALUES (?, ?, ?, ?);

-- name: ListNewestTurns :many
SELECT id, user_text, assistant_text
FROM turns
WHERE chat_id = ? AND thread_id = ? AND id > sqlc.arg(after_id) AND id <= sqlc.arg(through_id)
ORDER BY id DESC
LIMIT sqlc.arg(turn_limit);

-- name: ListOldestTurns :many
SELECT id, user_text, assistant_text
FROM turns
WHERE chat_id = ? AND thread_id = ? AND id > sqlc.arg(after_id) AND id <= sqlc.arg(through_id)
ORDER BY id ASC
LIMIT sqlc.arg(turn_limit);
