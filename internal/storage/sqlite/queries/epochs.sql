-- name: ActiveEpoch :one
SELECT * FROM context_epochs WHERE chat_id = ? AND thread_id = ? AND active = 1;

-- name: MemoryEpoch :one
SELECT * FROM context_epochs WHERE id = ?;

-- name: CreateEpoch :one
INSERT INTO context_epochs (chat_id, thread_id, base_through_id, owned_after_id, current_version, memory_version, summary, active)
VALUES (sqlc.arg(chat_id), sqlc.arg(thread_id), sqlc.arg(base_through_id), sqlc.arg(owned_after_id), sqlc.arg(owned_after_id), sqlc.arg(owned_after_id), sqlc.arg(summary), 1)
RETURNING id;

-- name: FinalizeEpochTurn :one
UPDATE context_epochs SET current_version = sqlc.arg(turn_id)
WHERE context_epochs.chat_id = sqlc.arg(chat_id)
  AND context_epochs.thread_id = sqlc.arg(thread_id)
  AND context_epochs.active = 1
  AND context_epochs.current_version < sqlc.arg(turn_id)
  AND EXISTS (
      SELECT 1 FROM turns AS t
      WHERE t.id = sqlc.arg(turn_id) AND t.chat_id = context_epochs.chat_id
        AND t.thread_id = context_epochs.thread_id AND t.memory_excluded = 0
  )
RETURNING id;

-- name: LastTurnAtOrBefore :one
SELECT id FROM turns WHERE chat_id = ? AND thread_id = ? AND id <= sqlc.arg(through_id)
ORDER BY id DESC LIMIT 1;

-- name: SealEpoch :exec
UPDATE context_epochs SET active = 0 WHERE id = ? AND active = 1;

-- name: SealAllActiveEpochs :exec
UPDATE context_epochs SET active = 0 WHERE active = 1 AND NOT (chat_id = 0 AND thread_id < 0);

-- name: AdvanceEpochMemory :execrows
UPDATE context_epochs SET memory_version = sqlc.arg(version)
WHERE id = sqlc.arg(id) AND memory_version <= sqlc.arg(version) AND current_version >= sqlc.arg(version);

-- name: RecoverEpochTurns :many
UPDATE context_epochs
SET current_version = (SELECT max(t.id) FROM turns t WHERE t.chat_id=context_epochs.chat_id AND t.thread_id=context_epochs.thread_id AND t.memory_excluded = 0)
WHERE active = 1
  AND NOT (context_epochs.chat_id = 0 AND context_epochs.thread_id < 0)
  AND current_version < (SELECT max(t.id) FROM turns t WHERE t.chat_id=context_epochs.chat_id AND t.thread_id=context_epochs.thread_id AND t.memory_excluded = 0)
RETURNING id;

-- name: RecoverScopedFeishuEpochTurns :many
UPDATE context_epochs
SET current_version = (SELECT max(t.id) FROM turns t WHERE t.chat_id=context_epochs.chat_id AND t.thread_id=context_epochs.thread_id AND t.memory_excluded = 0)
WHERE active = 1
  AND context_epochs.chat_id = 0 AND context_epochs.thread_id = sqlc.arg(thread_id)
  AND current_version < (SELECT max(t.id) FROM turns t WHERE t.chat_id=context_epochs.chat_id AND t.thread_id=context_epochs.thread_id AND t.memory_excluded = 0)
RETURNING id;

-- name: SaveMemoryReplyTarget :exec
INSERT INTO memory_reply_targets (turn_id, body) VALUES (?, ?);

-- name: ListMemoryEpochTurns :many
SELECT t.id, t.user_text, t.image_ids, t.assistant_text, CAST(COALESCE(r.body, '') AS TEXT) AS reply_target
FROM turns AS t LEFT JOIN memory_reply_targets AS r ON r.turn_id = t.id
WHERE t.chat_id = sqlc.arg(chat_id) AND t.thread_id = sqlc.arg(thread_id)
  AND t.memory_excluded = 0
  AND t.id > sqlc.arg(after_id) AND t.id <= sqlc.arg(through_id)
ORDER BY t.id LIMIT sqlc.arg(turn_limit);

-- name: HasExcludedMemoryAfter :one
SELECT EXISTS (
    SELECT 1 FROM turns WHERE chat_id = 0 AND thread_id = sqlc.arg(thread_id)
      AND id > sqlc.arg(after_id) AND memory_excluded = 1
);
