-- name: ListTickers :many
SELECT * FROM session_tickers
WHERE chat_id = ? AND thread_id = ? AND (expires_at IS NULL OR (expires_at >= sqlc.arg(now) AND next_at <= expires_at))
ORDER BY name;

-- name: SetTicker :execrows
INSERT INTO session_tickers (chat_id, thread_id, name, description, interval_ns, expires_at, next_at)
SELECT sqlc.arg(chat_id), sqlc.arg(thread_id), sqlc.arg(name), sqlc.arg(description), sqlc.arg(interval_ns), sqlc.narg(expires_at), sqlc.arg(next_at)
WHERE EXISTS (SELECT 1 FROM session_tickers AS t WHERE t.chat_id = sqlc.arg(chat_id) AND t.thread_id = sqlc.arg(thread_id) AND t.name = sqlc.arg(name))
   OR (SELECT count(*) FROM session_tickers AS t WHERE t.chat_id = sqlc.arg(chat_id) AND t.thread_id = sqlc.arg(thread_id)) < sqlc.arg(max_tickers)
ON CONFLICT(chat_id, thread_id, name) DO UPDATE SET
    description = excluded.description, interval_ns = excluded.interval_ns,
    expires_at = excluded.expires_at, next_at = excluded.next_at;

-- name: RemoveTicker :execrows
DELETE FROM session_tickers WHERE chat_id = ? AND thread_id = ? AND name = ?;

-- name: ClearTickers :exec
DELETE FROM session_tickers WHERE chat_id = ? AND thread_id = ?;

-- name: ClearTickerEvents :exec
DELETE FROM session_ticker_events WHERE chat_id = ? AND thread_id = ?;

-- name: PruneGroupTickers :exec
DELETE FROM session_tickers
WHERE chat_id < 0 AND chat_id NOT IN (SELECT value FROM json_each(CAST(sqlc.arg(allowed_chat_ids) AS TEXT)));

-- name: PruneGroupTickerEvents :exec
DELETE FROM session_ticker_events
WHERE chat_id < 0 AND chat_id NOT IN (SELECT value FROM json_each(CAST(sqlc.arg(allowed_chat_ids) AS TEXT)));

-- name: ListOverdueTickers :many
SELECT * FROM session_tickers WHERE chat_id = ? AND next_at <= sqlc.arg(now);

-- name: DeleteExpiredTickers :exec
DELETE FROM session_tickers WHERE chat_id = ? AND expires_at <= sqlc.arg(now);

-- name: DeleteExhaustedTickers :exec
DELETE FROM session_tickers WHERE chat_id = ? AND next_at > expires_at;

-- name: PendingTickerTopics :many
SELECT DISTINCT thread_id FROM session_ticker_events WHERE chat_id = ?
ORDER BY thread_id LIMIT sqlc.arg(topic_limit);

-- name: HasPendingTickerEvents :one
SELECT EXISTS (SELECT 1 FROM session_ticker_events WHERE chat_id = ? AND thread_id = ?);

-- name: ActiveTickerChats :many
SELECT CAST(allowed.value AS INTEGER) AS chat_id
FROM json_each(CAST(sqlc.arg(allowed_chat_ids) AS TEXT)) AS allowed
WHERE EXISTS (
    SELECT 1 FROM session_tickers AS t
    WHERE t.chat_id = allowed.value AND t.next_at <= sqlc.arg(now) AND (t.expires_at IS NULL OR t.next_at <= t.expires_at)
) OR EXISTS (
    SELECT 1 FROM session_ticker_events AS e WHERE e.chat_id = allowed.value
);

-- name: DueTickerTopics :many
SELECT DISTINCT thread_id FROM session_tickers
WHERE chat_id = ? AND next_at <= sqlc.arg(now) AND (expires_at IS NULL OR next_at <= expires_at)
ORDER BY thread_id LIMIT sqlc.arg(topic_limit);

-- name: NextDueTicker :one
-- Use the per-key primary index before sorting the bounded timer set.
SELECT t.* FROM session_tickers AS t INDEXED BY sqlite_autoindex_session_tickers_1
WHERE t.chat_id = ? AND t.thread_id = ? AND t.next_at <= sqlc.arg(now) AND (t.expires_at IS NULL OR t.next_at <= t.expires_at)
AND NOT EXISTS (
    SELECT 1 FROM session_ticker_events AS e WHERE e.chat_id = t.chat_id AND e.thread_id = t.thread_id
    LIMIT 1 OFFSET sqlc.arg(last_pending_slot)
)
ORDER BY t.next_at, t.name LIMIT 1;

-- name: AdvanceTicker :exec
UPDATE session_tickers SET next_at = sqlc.arg(next_at)
WHERE chat_id = sqlc.arg(chat_id) AND thread_id = sqlc.arg(thread_id) AND name = sqlc.arg(name);

-- name: InsertTickerEvent :exec
INSERT INTO session_ticker_events (chat_id, thread_id, name, description, scheduled_at, last_trigger) VALUES (?, ?, ?, ?, ?, ?);

-- name: AnnounceTickerEvents :many
UPDATE session_ticker_events SET announced = 1 WHERE id IN (
    SELECT e.id FROM session_ticker_events AS e WHERE e.chat_id = ? AND e.thread_id = ? AND e.announced = 0
    ORDER BY e.id LIMIT sqlc.arg(event_limit)
)
RETURNING *;

-- name: PeekTickerEvents :many
SELECT * FROM session_ticker_events WHERE chat_id = ? AND thread_id = ?
ORDER BY scheduled_at, id LIMIT sqlc.arg(event_limit);

-- name: TakeTickerEvents :many
DELETE FROM session_ticker_events WHERE id IN (
    SELECT e.id FROM session_ticker_events AS e WHERE e.chat_id = ? AND e.thread_id = ?
    ORDER BY e.scheduled_at, e.id LIMIT sqlc.arg(event_limit)
)
RETURNING *;

-- name: ListOverdueFeishuTickers :many
SELECT * FROM session_tickers INDEXED BY sqlite_autoindex_session_tickers_1
WHERE chat_id = 0 AND thread_id = ? AND next_at <= sqlc.arg(now);

-- name: DeleteExpiredFeishuTickers :exec
DELETE FROM session_tickers INDEXED BY sqlite_autoindex_session_tickers_1
WHERE chat_id = 0 AND thread_id = ? AND expires_at <= sqlc.arg(now);

-- name: DeleteExhaustedFeishuTickers :exec
DELETE FROM session_tickers INDEXED BY sqlite_autoindex_session_tickers_1
WHERE chat_id = 0 AND thread_id = ? AND next_at > expires_at;
