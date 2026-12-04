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

-- name: MergeMemoryRollupActivation :exec
INSERT INTO memory_rollup_activation (id, first_day, first_week)
VALUES (1, ?, ?)
ON CONFLICT (id) DO UPDATE SET first_day = excluded.first_day, first_week = excluded.first_week
WHERE excluded.first_day < memory_rollup_activation.first_day;

-- name: ListMemoryRollupSources :many
SELECT kind, source FROM memory_rollup_sources ORDER BY kind, source;
