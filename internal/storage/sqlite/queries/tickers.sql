-- name: CountOtherTickers :one
SELECT count(*) FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id) AND name<>sqlc.arg(name);

-- name: UpsertTicker :exec
INSERT INTO session_tickers (conversation_id,name,description,interval_ns,next_at,expires_at,command,origin_turn_id)
VALUES (sqlc.arg(conversation_id),sqlc.arg(name),sqlc.arg(description),sqlc.arg(interval_ns),sqlc.arg(next_at),sqlc.narg(expires_at),sqlc.narg(command),
    COALESCE((SELECT t.id FROM turns t JOIN turn_steps i ON i.turn_id=t.id
      WHERE t.id=CAST(sqlc.arg(origin_turn_id) AS INTEGER) AND t.conversation_id=sqlc.arg(conversation_id)
        AND t.state='running' AND i.input_source='user' AND json_type(i.input_metadata, '$.authored')='object'
      LIMIT 1), 0))
ON CONFLICT(conversation_id,name) DO UPDATE SET description=excluded.description,
    interval_ns=excluded.interval_ns,next_at=excluded.next_at,expires_at=excluded.expires_at,command=excluded.command,origin_turn_id=excluded.origin_turn_id;

-- name: DeleteTicker :execrows
DELETE FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id) AND name=sqlc.arg(name);

-- name: ListTickers :many
SELECT name,description,interval_ns,next_at,expires_at,command FROM session_tickers
WHERE conversation_id=sqlc.arg(conversation_id) ORDER BY name;

-- name: CountTickerEvents :one
SELECT count(*) FROM ticker_events WHERE conversation_id=sqlc.arg(conversation_id);

-- name: GetDueTicker :one
SELECT name,description,next_at,interval_ns,expires_at,command,origin_turn_id FROM session_tickers
WHERE conversation_id=sqlc.arg(conversation_id) AND next_at<=sqlc.arg(now_at)
  AND (expires_at IS NULL OR next_at<=expires_at)
ORDER BY next_at,name LIMIT 1;

-- name: InsertTickerEvent :one
INSERT INTO ticker_events (conversation_id,ticker_name,description,scheduled_at,is_last_trigger,command,origin_turn_id)
VALUES (sqlc.arg(conversation_id),sqlc.arg(ticker_name),sqlc.arg(description),sqlc.arg(scheduled_at),sqlc.arg(is_last_trigger),sqlc.narg(command),CAST(sqlc.arg(origin_turn_id) AS INTEGER)) RETURNING id;

-- name: AdvanceTicker :exec
UPDATE session_tickers SET next_at=sqlc.arg(next_at) WHERE conversation_id=sqlc.arg(conversation_id) AND name=sqlc.arg(name);

-- name: ListTickerEvents :many
SELECT id,ticker_name,description,scheduled_at,is_last_trigger,announce_attempted,command,command_result,origin_turn_id
FROM ticker_events WHERE conversation_id=sqlc.arg(conversation_id)
  AND (CAST(sqlc.arg(unannounced) AS INTEGER)=0 OR announce_attempted=0)
ORDER BY scheduled_at,id LIMIT sqlc.arg(page_size);

-- name: MarkTickerAnnounced :execrows
UPDATE ticker_events SET announce_attempted=1 WHERE conversation_id=sqlc.arg(conversation_id) AND id=sqlc.arg(event_id);

-- name: ClaimTickerEvent :execrows
DELETE FROM ticker_events WHERE conversation_id=sqlc.arg(conversation_id) AND id=sqlc.arg(event_id);

-- name: ListStaleTickers :many
SELECT name,next_at,interval_ns,expires_at FROM session_tickers
WHERE conversation_id=sqlc.arg(conversation_id) AND next_at<=sqlc.arg(cutoff);

-- name: HasChannelWork :one
SELECT CAST(EXISTS(
    SELECT 1 FROM session_tickers t WHERE t.conversation_id=sqlc.arg(conversation_id) AND next_at<=sqlc.arg(now_at)
    UNION ALL SELECT 1 FROM ticker_events e WHERE e.conversation_id=sqlc.arg(conversation_id)
    UNION ALL SELECT 1 FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
      WHERE j.conversation_id=sqlc.arg(conversation_id) AND j.completion_pending=1
) AS INTEGER);

-- name: DeleteConversationTickers :execrows
DELETE FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id);

-- name: DeleteConversationTickerEvents :execrows
DELETE FROM ticker_events WHERE conversation_id=sqlc.arg(conversation_id);

-- name: DeleteScheduledTicker :exec
DELETE FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id) AND name=sqlc.arg(name);

-- name: GetTickerCommand :one
SELECT e.command,e.command_result
FROM ticker_events e JOIN conversations c ON c.id=e.conversation_id
WHERE e.conversation_id=sqlc.arg(conversation_id) AND e.id=sqlc.arg(event_id)
  AND c.generation=sqlc.arg(generation);

-- name: SaveTickerCommandResult :execrows
UPDATE ticker_events SET command_result=sqlc.narg(command_result)
WHERE ticker_events.conversation_id=sqlc.arg(conversation_id) AND ticker_events.id=sqlc.arg(event_id)
  AND ticker_events.command IS NOT NULL AND ticker_events.command_result IS NULL
  AND EXISTS (SELECT 1 FROM conversations c WHERE c.id=ticker_events.conversation_id AND c.generation=sqlc.arg(generation));
