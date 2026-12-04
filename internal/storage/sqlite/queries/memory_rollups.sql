-- name: RecordMemoryRollupActivation :exec
INSERT INTO memory_rollup_activation (id, first_day, first_week)
VALUES (1, ?, ?)
ON CONFLICT (id) DO NOTHING;

-- name: GetMemoryRollupActivation :one
SELECT first_day, first_week
FROM memory_rollup_activation
WHERE id = 1;

-- name: MemoryRollupDone :one
SELECT EXISTS (
    SELECT 1 FROM memory_rollup_sources WHERE kind = ? AND source = ?
);

-- name: CompleteMemoryRollup :exec
INSERT INTO memory_rollup_sources (kind, source)
VALUES (?, ?)
ON CONFLICT (kind, source) DO NOTHING;
