-- name: SavePendingInput :one
INSERT INTO pending_inputs(conversation_id,native_key,payload,incognito_reset) VALUES(?,?,?,?)
ON CONFLICT(conversation_id,native_key) DO NOTHING
RETURNING id;

-- name: ListPendingInputs :many
SELECT id, native_key, payload, incognito_reset FROM pending_inputs
WHERE conversation_id=? AND payload IS NOT NULL AND id>sqlc.arg(after_id) ORDER BY id LIMIT 128;

-- name: DispatchPendingInput :execrows
UPDATE pending_inputs SET payload=NULL WHERE conversation_id=? AND id=? AND payload IS NOT NULL;

-- name: PruneDispatchedInputs :exec
DELETE FROM pending_inputs WHERE pending_inputs.conversation_id=sqlc.arg(conversation_id) AND pending_inputs.payload IS NULL AND pending_inputs.id<=
    (SELECT old.id FROM pending_inputs old WHERE old.conversation_id=sqlc.arg(conversation_id) AND old.payload IS NULL
     ORDER BY old.id DESC LIMIT 1 OFFSET 4096);

-- name: ClearPendingInputs :exec
UPDATE pending_inputs SET payload=NULL WHERE conversation_id=? AND payload IS NOT NULL;

-- name: ClearPendingInputsBefore :exec
UPDATE pending_inputs SET payload=NULL WHERE conversation_id=? AND id<sqlc.arg(before_id) AND payload IS NOT NULL;

-- name: PendingIncognitoReset :one
SELECT id FROM pending_inputs WHERE conversation_id=? AND id=? AND incognito_reset=1 AND payload IS NOT NULL;

-- name: ListPendingInputScopes :many
SELECT c.id, h.chat_kind, h.external_chat_key, c.external_thread_key
FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
WHERE h.channel=? AND h.connector_key=? AND h.principal_key=? AND c.id>sqlc.arg(after_id)
AND EXISTS(SELECT 1 FROM pending_inputs p WHERE p.conversation_id=c.id AND p.payload IS NOT NULL)
ORDER BY c.id LIMIT 128;
