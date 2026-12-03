-- name: LoadContext :one
SELECT CAST(COALESCE(c.through_id, 0) AS INTEGER) AS through_id,
       CAST(COALESCE(c.summary, '') AS TEXT) AS summary,
       CAST(COALESCE((SELECT id FROM turns WHERE turns.chat_id = sqlc.arg(chat_id)
           AND turns.thread_id = sqlc.arg(thread_id) ORDER BY id DESC LIMIT 1), 0) AS INTEGER) AS last_id
FROM (SELECT 1) AS base
LEFT JOIN conversation_contexts AS c ON c.chat_id = sqlc.arg(chat_id) AND c.thread_id = sqlc.arg(thread_id);

-- name: SaveCompaction :execrows
INSERT INTO conversation_contexts (chat_id, thread_id, through_id, summary)
SELECT sqlc.arg(chat_id), sqlc.arg(thread_id), sqlc.arg(through_id), sqlc.arg(summary)
FROM (SELECT 1) AS base
LEFT JOIN conversation_contexts AS c ON c.chat_id = sqlc.arg(chat_id) AND c.thread_id = sqlc.arg(thread_id)
WHERE COALESCE(c.through_id, 0) = CAST(sqlc.arg(expected_through_id) AS INTEGER)
  AND COALESCE(c.summary, '') = CAST(sqlc.arg(expected_summary) AS TEXT)
  AND EXISTS (SELECT 1 FROM turns WHERE turns.id = sqlc.arg(through_id)
      AND turns.chat_id = sqlc.arg(chat_id) AND turns.thread_id = sqlc.arg(thread_id))
ON CONFLICT(chat_id, thread_id) DO UPDATE SET through_id = excluded.through_id, summary = excluded.summary;

-- name: ResetContext :exec
INSERT INTO conversation_contexts (chat_id, thread_id, through_id, summary, shell_generation)
SELECT sqlc.arg(chat_id), sqlc.arg(thread_id), COALESCE(MAX(id), 0), '', 1
FROM turns WHERE turns.chat_id = sqlc.arg(chat_id) AND turns.thread_id = sqlc.arg(thread_id)
ON CONFLICT(chat_id, thread_id) DO UPDATE SET through_id = excluded.through_id, summary = '',
    shell_generation = conversation_contexts.shell_generation + 1, routing_session_id = '';

-- name: LoadRoutingSessionID :one
SELECT routing_session_id FROM conversation_contexts
WHERE chat_id = ? AND thread_id = ? AND routing_session_id <> '';

-- name: InitRoutingSessionID :one
INSERT INTO conversation_contexts (chat_id, thread_id, through_id, summary, routing_session_id)
VALUES (?, ?, 0, '', ?)
ON CONFLICT(chat_id, thread_id) DO UPDATE
SET routing_session_id = CASE WHEN conversation_contexts.routing_session_id = ''
    THEN excluded.routing_session_id ELSE conversation_contexts.routing_session_id END
RETURNING routing_session_id;
