-- name: InsertTelegramMediaGroup :exec
INSERT INTO telegram_media_groups (chat_id, thread_id, group_id, user_id, kind)
VALUES (?, ?, ?, ?, ?);

-- name: InsertTelegramMediaGroupMember :exec
INSERT INTO telegram_media_group_members (chat_id, thread_id, group_id, message_id, reference, member_kind, caption)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: ListTelegramMediaGroup :many
SELECT g.group_id, g.kind, m.message_id, m.reference, m.member_kind, m.caption
FROM telegram_media_groups g
JOIN telegram_media_group_members m USING (chat_id, thread_id, group_id)
WHERE g.chat_id = ? AND g.thread_id = ? AND g.user_id = ?
AND (g.group_id = sqlc.arg(group_id) OR (
    sqlc.arg(group_id) = '' AND g.group_id = (
        SELECT x.group_id FROM telegram_media_group_members x
        WHERE x.chat_id = g.chat_id AND x.thread_id = g.thread_id AND x.message_id = sqlc.arg(message_id)
    )
))
ORDER BY m.message_id;
