-- name: SaveRestartRecovery :exec
INSERT INTO restart_recovery (conversation_id, message_id, displayed_text)
VALUES (?, ?, ?)
ON CONFLICT (conversation_id) DO UPDATE SET
    message_id = excluded.message_id,
    displayed_text = excluded.displayed_text
WHERE excluded.message_id <> '';

-- name: ClaimRestartRecovery :one
DELETE FROM restart_recovery WHERE conversation_id = ?
RETURNING message_id, displayed_text;

-- name: ListRestartRecovery :many
SELECT c.id, h.chat_kind, h.external_chat_key, c.external_thread_key
FROM restart_recovery r
JOIN conversations c ON c.id = r.conversation_id
JOIN channel_chats h ON h.id = c.chat_id
WHERE h.channel = ? AND h.connector_key = ? AND h.principal_key = ?
  AND c.id > sqlc.arg(after_id)
ORDER BY c.id
LIMIT 128;

-- name: RecordRestartProgress :exec
UPDATE restart_recovery SET message_id = ?, displayed_text = ?
WHERE conversation_id = ?;
