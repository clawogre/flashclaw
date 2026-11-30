-- name: InsertToolRound :one
INSERT INTO tool_rounds (turn_id, input_bytes, assistant_text)
SELECT turns.id, length(CAST(turns.user_text AS BLOB)), sqlc.arg(tool_text)
FROM turns
WHERE turns.id = sqlc.arg(turn_id) AND turns.chat_id = sqlc.arg(chat_id)
    AND turns.thread_id = sqlc.arg(thread_id) AND turns.assistant_text = ''
RETURNING id;

-- name: InsertToolCall :exec
INSERT INTO tool_calls (round_id, position, call_id, name, arguments)
VALUES (?, ?, ?, ?, ?);

-- name: SetToolResult :execrows
UPDATE tool_calls SET result = sqlc.arg(result)
WHERE round_id = sqlc.arg(round_id) AND position = sqlc.arg(position) AND result IS NULL
    AND EXISTS (
        SELECT 1 FROM tool_rounds JOIN turns ON turns.id = tool_rounds.turn_id
        WHERE tool_rounds.id = tool_calls.round_id AND turns.id = sqlc.arg(turn_id)
            AND turns.chat_id = sqlc.arg(chat_id) AND turns.thread_id = sqlc.arg(thread_id)
            AND turns.assistant_text = ''
    );

-- name: ListToolCalls :many
SELECT r.turn_id, r.id AS round_id, r.input_bytes,
    CAST(CASE WHEN c.position = 0 THEN r.assistant_text ELSE '' END AS TEXT) AS assistant_text,
    c.call_id, c.name, c.arguments, c.result
FROM tool_rounds r JOIN tool_calls c ON c.round_id = r.id JOIN turns t ON t.id = r.turn_id
WHERE t.id >= sqlc.arg(first_id) AND t.id <= sqlc.arg(last_id)
    AND t.chat_id = sqlc.arg(chat_id) AND t.thread_id = sqlc.arg(thread_id)
ORDER BY t.id, r.id, c.position;
