-- name: ActivateRollups :exec
INSERT INTO memory_rollup_settings (id,first_day,calendar_tz)
VALUES (1,sqlc.arg(first_day),sqlc.arg(calendar_tz)) ON CONFLICT(id) DO NOTHING;

-- name: GetRollupSettings :one
SELECT first_day, calendar_tz FROM memory_rollup_settings WHERE id=1;

-- name: GetRollupResult :one
SELECT outcome FROM memory_rollup_results WHERE kind=sqlc.arg(kind) AND source_day=sqlc.arg(source_day);

-- name: CompleteRollup :execrows
INSERT INTO memory_rollup_results (kind,source_day,outcome)
VALUES (sqlc.arg(kind),sqlc.arg(source_day),sqlc.arg(outcome))
ON CONFLICT(kind,source_day) DO UPDATE SET outcome=excluded.outcome
WHERE memory_rollup_results.outcome=excluded.outcome;
