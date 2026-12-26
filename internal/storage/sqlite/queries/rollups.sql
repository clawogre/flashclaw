-- name: ActivateRollups :exec
INSERT INTO memory_rollup_settings (id,first_day,calendar_tz)
VALUES (1,sqlc.arg(first_day),sqlc.arg(calendar_tz)) ON CONFLICT(id) DO NOTHING;

-- name: GetRollupSettings :one
SELECT first_day, calendar_tz FROM memory_rollup_settings WHERE id=1;
