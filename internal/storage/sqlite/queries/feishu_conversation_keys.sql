-- name: InsertFeishuConversationKey :exec
INSERT INTO feishu_conversation_keys (app_id, user_open_id, chat_id, chat_kind, memory_identity)
SELECT sqlc.arg(app_id), sqlc.arg(user_open_id), sqlc.arg(chat_id), sqlc.arg(chat_kind), lower(hex(randomblob(32)))
WHERE NOT EXISTS (
    SELECT 1 FROM feishu_conversation_keys
    WHERE app_id = sqlc.arg(app_id) AND user_open_id = sqlc.arg(user_open_id)
      AND chat_id = sqlc.arg(chat_id) AND chat_kind = sqlc.arg(chat_kind)
)
ON CONFLICT (app_id, user_open_id, chat_id, chat_kind) DO NOTHING;

-- name: FindFeishuConversationKey :one
SELECT id FROM feishu_conversation_keys
WHERE app_id = ? AND user_open_id = ? AND chat_id = ? AND chat_kind = ?;

-- name: LoadFeishuConversationKey :one
SELECT app_id, user_open_id, chat_id, chat_kind FROM feishu_conversation_keys WHERE id = ?;

-- name: ListFeishuMappings :many
SELECT id, app_id, user_open_id, chat_id, chat_kind
FROM feishu_conversation_keys
WHERE app_id = ? AND user_open_id = ? AND id > sqlc.arg(after_id)
ORDER BY id LIMIT sqlc.arg(page_size);

-- name: LoadFeishuMemoryPosition :one
SELECT memory_identity, memory_cursor FROM feishu_conversation_keys WHERE id = ?;

-- name: SetFeishuMappingCursor :exec
UPDATE feishu_conversation_keys SET memory_cursor = sqlc.arg(epoch_id) WHERE id = sqlc.arg(scope_id);

-- name: NextScopedFeishuEpoch :one
SELECT id FROM context_epochs
WHERE chat_id = 0 AND thread_id = sqlc.arg(thread_id)
  AND id > sqlc.arg(after_epoch) AND current_version > memory_version
ORDER BY id LIMIT 1;
