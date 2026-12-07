-- name: GetActiveEpoch :one
SELECT * FROM context_epochs WHERE conversation_id=sqlc.arg(conversation_id) AND closed_at IS NULL;

-- name: GetEpoch :one
SELECT * FROM context_epochs WHERE conversation_id=sqlc.arg(conversation_id) AND id=sqlc.arg(epoch_id);

-- name: ListPendingEpochs :many
SELECT * FROM context_epochs
WHERE conversation_id=sqlc.arg(conversation_id) AND id>sqlc.arg(after_id)
  AND stable_through_turn_id>memorized_through_turn_id
  AND (CAST(sqlc.arg(prepared) AS INTEGER)=0 OR pending_daily_day IS NOT NULL)
ORDER BY id LIMIT sqlc.arg(page_size);

-- name: HasExcludedTurns :one
SELECT CAST(EXISTS(SELECT 1 FROM turns
    WHERE conversation_id=sqlc.arg(conversation_id) AND id>sqlc.arg(after_id) AND id<=sqlc.arg(through_id)
      AND memory_excluded=1) AS INTEGER);

-- name: CloseEpoch :execrows
UPDATE context_epochs SET closed_at=sqlc.narg(closed_at) WHERE id=sqlc.arg(epoch_id) AND closed_at IS NULL;

-- name: InsertEpoch :exec
INSERT INTO context_epochs (conversation_id,base_summary,base_summary_memory_safe,base_through_turn_id,
    owned_after_turn_id,stable_through_turn_id,memorized_through_turn_id)
VALUES (sqlc.arg(conversation_id),sqlc.arg(base_summary),sqlc.arg(base_summary_memory_safe),sqlc.arg(base_through_turn_id),
    sqlc.arg(stable_through_turn_id),sqlc.arg(stable_through_turn_id),sqlc.arg(stable_through_turn_id));

-- name: IsFinishedTurn :one
SELECT CAST(EXISTS(SELECT 1 FROM turns
    WHERE conversation_id=sqlc.arg(conversation_id) AND id=sqlc.arg(turn_id) AND state<>'running') AS INTEGER);

-- name: ClearDaily :execrows
UPDATE context_epochs SET pending_daily_day=NULL, pending_daily_through_turn_id=NULL
WHERE id=sqlc.arg(epoch_id) AND conversation_id=sqlc.arg(conversation_id)
  AND pending_daily_day=sqlc.narg(day) AND pending_daily_through_turn_id=sqlc.narg(through_id);

-- name: PrepareDaily :execrows
UPDATE context_epochs SET pending_daily_day=sqlc.narg(day), pending_daily_through_turn_id=sqlc.arg(through_id)
WHERE id=sqlc.arg(epoch_id) AND conversation_id=sqlc.arg(conversation_id)
  AND memorized_through_turn_id=sqlc.arg(from_id) AND stable_through_turn_id>=sqlc.arg(through_id)
  AND pending_daily_day IS NULL;

-- name: ConfirmDaily :execrows
UPDATE context_epochs SET memorized_through_turn_id=sqlc.arg(through_id), pending_daily_day=NULL, pending_daily_through_turn_id=NULL
WHERE id=sqlc.arg(epoch_id) AND conversation_id=sqlc.arg(conversation_id)
  AND memorized_through_turn_id=sqlc.arg(from_id) AND stable_through_turn_id>=sqlc.arg(through_id)
  AND pending_daily_day=sqlc.narg(day) AND pending_daily_through_turn_id=sqlc.arg(through_id);

-- name: MemorizeNoChange :execrows
UPDATE context_epochs SET memorized_through_turn_id=sqlc.arg(through_id)
WHERE id=sqlc.arg(epoch_id) AND conversation_id=sqlc.arg(conversation_id)
  AND memorized_through_turn_id=sqlc.arg(from_id) AND stable_through_turn_id>=sqlc.arg(through_id)
  AND pending_daily_day IS NULL;

-- name: AdvanceStable :execrows
UPDATE context_epochs SET stable_through_turn_id=sqlc.arg(turn_id)
WHERE conversation_id=sqlc.arg(conversation_id) AND closed_at IS NULL AND stable_through_turn_id<sqlc.arg(turn_id);
