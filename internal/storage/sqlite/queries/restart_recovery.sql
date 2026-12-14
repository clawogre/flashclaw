-- name: FindRestartOrigin :one
SELECT c.generation
FROM turns t
JOIN conversations c ON c.id = t.conversation_id
JOIN context_epochs e ON e.conversation_id = c.id AND e.closed_at IS NULL
WHERE c.id = sqlc.arg(conversation_id) AND t.id = sqlc.arg(turn_row_id)
    AND t.id > e.owned_after_turn_id;

-- name: SaveRestartRecovery :exec
INSERT INTO restart_recovery (conversation_id, message_id, displayed_text, interrupted_turn_row_id, interrupted_generation)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (conversation_id) DO UPDATE SET
    message_id = CASE WHEN excluded.message_id <> '' THEN excluded.message_id ELSE restart_recovery.message_id END,
    displayed_text = CASE WHEN excluded.message_id <> '' THEN excluded.displayed_text ELSE restart_recovery.displayed_text END,
    interrupted_turn_row_id = excluded.interrupted_turn_row_id,
    interrupted_generation = excluded.interrupted_generation;

-- name: ClaimRestartRecovery :one
DELETE FROM restart_recovery WHERE conversation_id = ?
RETURNING message_id, displayed_text, interrupted_turn_row_id, interrupted_generation;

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

-- name: ListRestartShellEventSnapshots :many
SELECT CAST(COALESCE(i.input_metadata,'') AS TEXT) AS snapshot
FROM turn_steps i JOIN turns t ON t.id=i.turn_id
WHERE t.conversation_id=sqlc.arg(conversation_id) AND t.id=sqlc.arg(turn_row_id)
    AND i.input_source='shell_completion'
    AND EXISTS (SELECT 1 FROM turn_steps head WHERE head.turn_id=t.id AND head.seq=0 AND head.input_source='shell_completion')
    AND NOT EXISTS (SELECT 1 FROM turn_steps inp WHERE inp.turn_id=t.id AND inp.input_source IN ('user','ticker'))
ORDER BY i.seq;
