-- name: InsertFeishuConversationKey :exec
INSERT INTO feishu_conversation_keys (app_id, user_open_id, chat_id, chat_kind)
SELECT sqlc.arg(app_id), sqlc.arg(user_open_id), sqlc.arg(chat_id), sqlc.arg(chat_kind)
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
