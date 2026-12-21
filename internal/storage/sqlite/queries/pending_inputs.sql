-- name: SavePendingInput :one
INSERT INTO pending_inputs(conversation_id,native_key,payload) VALUES(?,?,?)
ON CONFLICT(conversation_id,native_key) DO NOTHING
RETURNING id;

-- name: ListPendingInputs :many
SELECT id, native_key, payload FROM pending_inputs
WHERE conversation_id=? AND id>sqlc.arg(after_id) ORDER BY id LIMIT 128;

-- name: DeletePendingInput :execrows
DELETE FROM pending_inputs WHERE conversation_id=? AND id=?;

-- name: ClearPendingInputs :exec
DELETE FROM pending_inputs WHERE conversation_id=?;

-- name: ListPendingInputScopes :many
SELECT c.id, h.chat_kind, h.external_chat_key, c.external_thread_key
FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
WHERE h.channel=? AND h.connector_key=? AND h.principal_key=? AND c.id>sqlc.arg(after_id)
AND EXISTS(SELECT 1 FROM pending_inputs p WHERE p.conversation_id=c.id)
ORDER BY c.id LIMIT 128;
