-- name: TelegramGroupTraceName :one
SELECT name FROM telegram_group_trace_names WHERE chat_id = ?;

-- name: SaveTelegramGroupTraceName :exec
INSERT INTO telegram_group_trace_names (chat_id, name) VALUES (?, ?)
ON CONFLICT (chat_id) DO UPDATE SET name = excluded.name;
