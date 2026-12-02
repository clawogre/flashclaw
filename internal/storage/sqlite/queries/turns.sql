-- name: BeginTurn :one
INSERT INTO turns (chat_id, thread_id, user_text, assistant_text, has_initial_image)
VALUES (?, ?, ?, '', ?)
RETURNING id;

-- name: AddTurnInputs :execrows
UPDATE turns SET user_text = user_text || char(10, 10) || sqlc.arg(inputs)
WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id) AND id = sqlc.arg(id) AND assistant_text = '';

-- name: FinishTurn :execrows
UPDATE turns SET assistant_text = ?
WHERE chat_id = ? AND thread_id = ? AND id = ? AND assistant_text = '';

-- name: ListNewestTurns :many
SELECT id, user_text, assistant_text, has_initial_image
FROM turns
WHERE chat_id = ? AND thread_id = ? AND id > sqlc.arg(after_id) AND id <= sqlc.arg(through_id)
ORDER BY id DESC
LIMIT sqlc.arg(turn_limit);

-- name: ListOldestTurns :many
SELECT id, user_text, assistant_text, has_initial_image
FROM turns
WHERE chat_id = ? AND thread_id = ? AND id > sqlc.arg(after_id) AND id <= sqlc.arg(through_id)
ORDER BY id ASC
LIMIT sqlc.arg(turn_limit);
