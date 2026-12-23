-- name: ToolErasurePage :many
SELECT turn_id,step_seq,position FROM tool_calls WHERE erased_at IS NULL
  AND (turn_id,step_seq,position) > (sqlc.arg(after_turn),sqlc.arg(after_step),sqlc.arg(after_position))
ORDER BY turn_id,step_seq,position LIMIT 128;

-- name: EraseToolPage :execrows
UPDATE tool_calls SET arguments='{}', result=NULL, image_ids='[]', erased_at=sqlc.arg(erased_at)
WHERE erased_at IS NULL
  AND (turn_id,step_seq,position) > (sqlc.arg(after_turn),sqlc.arg(after_step),sqlc.arg(after_position))
  AND (turn_id,step_seq,position) <= (sqlc.arg(last_turn),sqlc.arg(last_step),sqlc.arg(last_position))
  AND EXISTS (SELECT 1 FROM turns t JOIN context_epochs active ON active.conversation_id=t.conversation_id AND active.closed_at IS NULL
    WHERE t.id=tool_calls.turn_id AND t.state<>'running' AND t.id<=active.base_through_turn_id
      AND NOT EXISTS (SELECT 1 FROM context_epochs old WHERE old.conversation_id=t.conversation_id
        AND old.closed_at IS NOT NULL AND old.stable_through_turn_id>old.memorized_through_turn_id
        AND old.base_through_turn_id<t.id));
