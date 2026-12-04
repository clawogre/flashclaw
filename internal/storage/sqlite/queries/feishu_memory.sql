-- name: RegisterFeishuMemorySource :exec
INSERT INTO feishu_memory_sources (chat_digest, identity, is_group)
VALUES (?, ?, ?) ON CONFLICT (chat_digest) DO NOTHING;

-- name: GetFeishuMemorySource :one
SELECT chat_digest, identity, is_group, last_epoch FROM feishu_memory_sources WHERE chat_digest = ?;

-- name: ListFeishuMemorySources :many
SELECT chat_digest, identity, is_group, last_epoch FROM feishu_memory_sources WHERE chat_digest > sqlc.arg(after_digest)
ORDER BY chat_digest LIMIT sqlc.arg(page_size);

-- name: SetFeishuMemoryCursor :exec
UPDATE feishu_memory_sources SET last_epoch = sqlc.arg(epoch_id)
WHERE chat_digest = sqlc.arg(chat_digest) AND identity = sqlc.arg(identity);

-- name: NextFeishuMemoryEpoch :one
SELECT id FROM context_epochs
WHERE current_version > memory_version AND id > sqlc.arg(after_epoch)
  AND NOT (context_epochs.chat_id = 0 AND context_epochs.thread_id < 0)
ORDER BY id LIMIT 1;

-- name: HasExcludedMemoryThrough :one
SELECT EXISTS (
    SELECT 1 FROM turns WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id)
      AND id <= sqlc.arg(through_id) AND memory_excluded = 1
);

-- name: RecordFeishuDailyCommit :exec
INSERT INTO feishu_daily_commits (epoch_id, day) VALUES (?, ?)
ON CONFLICT (epoch_id) DO UPDATE SET day = excluded.day;

-- name: GetFeishuDailyCommit :one
SELECT day FROM feishu_daily_commits WHERE epoch_id = ?;

-- name: ClearFeishuDailyCommit :exec
DELETE FROM feishu_daily_commits WHERE epoch_id = ?;
