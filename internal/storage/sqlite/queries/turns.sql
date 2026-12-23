-- name: StartTurn :one
INSERT INTO turns (conversation_id,state,memory_excluded,started_at,generation)
SELECT c.id,'running',CAST(max(CAST(sqlc.arg(memory_excluded) AS INTEGER), EXISTS (SELECT 1 FROM incognito_sessions v WHERE v.conversation_id=c.id)) AS INTEGER),sqlc.arg(started_at),c.generation
FROM conversations c WHERE c.id=sqlc.arg(conversation_id) RETURNING id;

-- name: AppendInput :exec
INSERT INTO turn_steps (turn_id,seq,kind,input_source,body,input_metadata,image_ids)
VALUES (sqlc.arg(turn_id),sqlc.arg(seq),'input',sqlc.narg(input_source),sqlc.arg(body),sqlc.narg(input_metadata),sqlc.arg(image_ids));

-- name: NextStep :one
SELECT coalesce((SELECT max(seq)+1 FROM turn_steps WHERE turn_id=t.id),0)
FROM turns t WHERE t.id=sqlc.arg(turn_id) AND t.conversation_id=sqlc.arg(conversation_id) AND t.state='running';

-- name: AppendToolRound :exec
INSERT INTO turn_steps (turn_id,seq,kind,body) VALUES (sqlc.arg(turn_id),sqlc.arg(seq),'tool_round',sqlc.arg(body));

-- name: InsertToolCall :exec
INSERT INTO tool_calls (turn_id,step_seq,position,provider_call_id,tool_name,arguments)
VALUES (sqlc.arg(turn_id),sqlc.arg(step_seq),sqlc.arg(position),sqlc.arg(provider_call_id),sqlc.arg(tool_name),sqlc.arg(arguments));

-- name: RecordToolResult :execrows
UPDATE tool_calls SET result=sqlc.narg(result), image_ids=sqlc.arg(image_ids)
WHERE turn_id=sqlc.arg(turn_id) AND step_seq=sqlc.arg(step_seq) AND position=sqlc.arg(position)
  AND result IS NULL AND EXISTS (SELECT 1 FROM turns
      WHERE id=sqlc.arg(turn_id) AND conversation_id=sqlc.arg(conversation_id) AND state='running');

-- name: FinishTurn :execrows
UPDATE turns SET state=sqlc.arg(state), final_text=sqlc.narg(final_text), ended_at=sqlc.narg(ended_at)
WHERE id=sqlc.arg(turn_id) AND conversation_id=sqlc.arg(conversation_id) AND state='running';

-- name: GetRunningTurnID :one
SELECT id FROM turns WHERE conversation_id=sqlc.arg(conversation_id) AND state='running';

-- name: ListHistory :many
SELECT *
FROM turns WHERE conversation_id=sqlc.arg(conversation_id) AND id>sqlc.arg(after_id) AND id<=sqlc.arg(through_id)
ORDER BY id ASC LIMIT sqlc.arg(page_size);

-- name: ListRecentHistory :many
SELECT *
FROM turns WHERE conversation_id=sqlc.arg(conversation_id) AND id>sqlc.arg(after_id) AND id<=sqlc.arg(through_id)
ORDER BY id DESC LIMIT sqlc.arg(page_size);

-- name: ListTurnSteps :many
SELECT seq,kind,CAST(coalesce(input_source,'') AS TEXT) AS input_source,body,input_metadata,image_ids
FROM turn_steps WHERE turn_id=sqlc.arg(turn_id) ORDER BY seq;

-- name: ListToolCalls :many
SELECT provider_call_id,tool_name,arguments,result,image_ids,erased_at
FROM tool_calls WHERE turn_id=sqlc.arg(turn_id) AND step_seq=sqlc.arg(step_seq) ORDER BY position;

-- name: ListAuthoredTurnInputs :many
SELECT CAST(json_extract(i.input_metadata, '$.authored') AS TEXT) AS authored
FROM turn_steps i JOIN turns t ON t.id=i.turn_id
JOIN conversations c ON c.id=t.conversation_id
WHERE t.conversation_id=sqlc.arg(conversation_id) AND t.id=sqlc.arg(turn_id)
  AND t.generation=c.generation AND c.generation=sqlc.arg(generation) AND i.input_source='user'
  AND json_type(i.input_metadata, '$.authored')='object'
ORDER BY i.seq;

-- name: HasNewerAuthoredInput :one
SELECT CAST(EXISTS (
    SELECT 1 FROM turns t JOIN turn_steps i ON i.turn_id=t.id
    WHERE t.conversation_id=sqlc.arg(conversation_id) AND t.id>sqlc.arg(origin_turn_id)
      AND i.input_source='user'
      AND COALESCE(json_type(i.input_metadata, '$.platform_restart'), '') <> 'true'
) AS INTEGER);

-- name: HasOtherNewerAuthoredInput :one
SELECT CAST(EXISTS (
    SELECT 1 FROM turns t JOIN turn_steps i ON i.turn_id=t.id
    WHERE t.conversation_id=sqlc.arg(conversation_id) AND t.id>sqlc.arg(origin_turn_id)
      AND t.id<>sqlc.arg(evaluated_turn_id) AND i.input_source='user'
      AND COALESCE(json_type(i.input_metadata, '$.platform_restart'), '') <> 'true'
) AS INTEGER);

-- name: ListLaterDeliveryInputs :many
SELECT t.id AS turn_id, i.seq, t.state, CAST(COALESCE(t.generation, -1) AS INTEGER) AS generation,
    CAST(COALESCE(json_extract(i.input_metadata, '$.authored'), '') AS TEXT) AS authored
FROM turns t JOIN turn_steps i ON i.turn_id=t.id
JOIN conversations c ON c.id=t.conversation_id
WHERE t.conversation_id=sqlc.arg(conversation_id) AND c.generation=sqlc.arg(generation)
  AND t.id>sqlc.arg(origin_turn_id) AND t.id<>sqlc.arg(evaluated_turn_id) AND i.input_source='user'
  AND COALESCE(json_type(i.input_metadata, '$.platform_restart'), '') <> 'true'
ORDER BY t.id, i.seq LIMIT sqlc.arg(max_rows);

-- name: ClaimTelegramArtifactAttempt :execrows
INSERT INTO telegram_artifact_attempts (conversation_id,source_message_id)
SELECT c.id,CAST(sqlc.arg(source_message_id) AS INTEGER)
FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
WHERE h.channel='telegram' AND c.id=sqlc.arg(conversation_id) AND c.generation=sqlc.arg(generation)
ON CONFLICT DO NOTHING;
