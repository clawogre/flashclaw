-- name: FindConversation :one
SELECT c.id FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
WHERE h.channel=sqlc.arg(channel) AND h.connector_key=sqlc.arg(connector_key)
  AND h.principal_key=sqlc.arg(principal_key) AND h.chat_kind=sqlc.arg(chat_kind)
  AND h.external_chat_key=sqlc.arg(external_chat_key) AND c.external_thread_key=sqlc.arg(external_thread_key);

-- name: UpsertChat :one
INSERT INTO channel_chats (channel, connector_key, principal_key, chat_kind, external_chat_key, display_name)
VALUES (sqlc.arg(channel), sqlc.arg(connector_key), sqlc.arg(principal_key), sqlc.arg(chat_kind), sqlc.arg(external_chat_key), sqlc.narg(display_name))
ON CONFLICT(channel,connector_key,principal_key,chat_kind,external_chat_key)
DO UPDATE SET display_name=coalesce(excluded.display_name,channel_chats.display_name)
RETURNING id;

-- name: InsertConversation :exec
INSERT INTO conversations (chat_id, external_thread_key)
VALUES (sqlc.arg(chat_id), sqlc.arg(external_thread_key)) ON CONFLICT(chat_id,external_thread_key) DO NOTHING;

-- name: FindConversationByThread :one
SELECT id FROM conversations WHERE chat_id=sqlc.arg(chat_id) AND external_thread_key=sqlc.arg(external_thread_key);

-- name: EnsureActiveEpoch :exec
INSERT INTO context_epochs (conversation_id) VALUES (sqlc.arg(conversation_id))
ON CONFLICT(conversation_id) WHERE closed_at IS NULL DO NOTHING;

-- name: GetSettings :one
SELECT model_ref, routing_session_id, generation FROM conversations WHERE id=sqlc.arg(conversation_id);

-- name: SetModel :exec
UPDATE conversations SET model_ref=sqlc.narg(model_ref) WHERE id=sqlc.arg(conversation_id);

-- name: SetRoute :execrows
UPDATE conversations SET routing_session_id=sqlc.narg(routing_session_id)
WHERE id=sqlc.arg(conversation_id) AND generation=sqlc.arg(generation);

-- name: ListCandidateConversations :many
SELECT c.id, h.chat_kind, h.external_chat_key, c.external_thread_key
FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
WHERE h.channel=sqlc.arg(channel) AND h.connector_key=sqlc.arg(connector_key)
  AND h.principal_key=sqlc.arg(principal_key) AND c.id>sqlc.arg(after_id)
ORDER BY c.id LIMIT sqlc.arg(page_size);

-- name: EnsureRoute :one
UPDATE conversations SET routing_session_id=coalesce(routing_session_id, sqlc.arg(candidate))
WHERE id=sqlc.arg(conversation_id) RETURNING CAST(routing_session_id AS TEXT);

-- name: ResetConversation :exec
UPDATE conversations SET generation=generation+1, routing_session_id=NULL WHERE id=sqlc.arg(conversation_id);

-- name: GetGeneration :one
SELECT generation FROM conversations WHERE id=sqlc.arg(conversation_id);

-- name: GetGroupDisplayName :one
SELECT CAST(coalesce(display_name,'') AS TEXT) FROM channel_chats
WHERE channel=sqlc.arg(channel) AND connector_key=sqlc.arg(connector_key)
  AND principal_key=sqlc.arg(principal_key) AND chat_kind='group' AND external_chat_key=sqlc.arg(external_chat_key);

-- name: SaveGroupDisplayName :exec
INSERT INTO channel_chats (channel, connector_key, principal_key, chat_kind, external_chat_key, display_name)
VALUES (sqlc.arg(channel), sqlc.arg(connector_key), sqlc.arg(principal_key), 'group', sqlc.arg(external_chat_key), sqlc.narg(display_name))
ON CONFLICT(channel,connector_key,principal_key,chat_kind,external_chat_key) DO UPDATE SET display_name=excluded.display_name;

-- name: PruneTelegramGroupTickerEvents :exec
DELETE FROM ticker_events WHERE conversation_id IN (
    SELECT c.id FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
    WHERE h.channel='telegram' AND h.connector_key=sqlc.arg(connector_key)
      AND h.principal_key=sqlc.arg(principal_key) AND h.chat_kind='group'
      AND h.external_chat_key NOT IN (SELECT value FROM json_each(CAST(sqlc.arg(allowed_chats) AS TEXT)))
);

-- name: PruneTelegramGroupTickers :exec
DELETE FROM session_tickers WHERE conversation_id IN (
    SELECT c.id FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
    WHERE h.channel='telegram' AND h.connector_key=sqlc.arg(connector_key)
      AND h.principal_key=sqlc.arg(principal_key) AND h.chat_kind='group'
      AND h.external_chat_key NOT IN (SELECT value FROM json_each(CAST(sqlc.arg(allowed_chats) AS TEXT)))
);
