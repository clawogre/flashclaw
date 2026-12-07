-- name: CountOtherTickers :one
SELECT count(*) FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id) AND name<>sqlc.arg(name);

-- name: UpsertTicker :exec
INSERT INTO session_tickers (conversation_id,name,description,interval_ns,next_at,expires_at)
VALUES (sqlc.arg(conversation_id),sqlc.arg(name),sqlc.arg(description),sqlc.arg(interval_ns),sqlc.arg(next_at),sqlc.narg(expires_at))
ON CONFLICT(conversation_id,name) DO UPDATE SET description=excluded.description,
    interval_ns=excluded.interval_ns,next_at=excluded.next_at,expires_at=excluded.expires_at;

-- name: DeleteTicker :execrows
DELETE FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id) AND name=sqlc.arg(name);

-- name: ListTickers :many
SELECT name,description,interval_ns,next_at,expires_at FROM session_tickers
WHERE conversation_id=sqlc.arg(conversation_id) ORDER BY name;

-- name: CountTickerEvents :one
SELECT count(*) FROM ticker_events WHERE conversation_id=sqlc.arg(conversation_id);

-- name: GetDueTicker :one
SELECT name,description,next_at,interval_ns,expires_at FROM session_tickers
WHERE conversation_id=sqlc.arg(conversation_id) AND next_at<=sqlc.arg(now_at)
  AND (expires_at IS NULL OR next_at<=expires_at)
ORDER BY next_at,name LIMIT 1;

-- name: InsertTickerEvent :exec
INSERT INTO ticker_events (conversation_id,ticker_name,description,scheduled_at,is_last_trigger)
VALUES (sqlc.arg(conversation_id),sqlc.arg(ticker_name),sqlc.arg(description),sqlc.arg(scheduled_at),sqlc.arg(is_last_trigger));

-- name: AdvanceTicker :exec
UPDATE session_tickers SET next_at=sqlc.arg(next_at) WHERE conversation_id=sqlc.arg(conversation_id) AND name=sqlc.arg(name);

-- name: ListTickerEvents :many
SELECT id,ticker_name,description,scheduled_at,is_last_trigger,announce_attempted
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

-- name: DeleteConversationTickers :exec
DELETE FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id);

-- name: DeleteConversationTickerEvents :exec
DELETE FROM ticker_events WHERE conversation_id=sqlc.arg(conversation_id);

-- name: DeleteScheduledTicker :exec
DELETE FROM session_tickers WHERE conversation_id=sqlc.arg(conversation_id) AND name=sqlc.arg(name);
