-- name: RegisterScopedFeishuImage :exec
INSERT INTO feishu_images (scope_id, id, sha1, suffix, size_bytes, width, height,
    original_sha1, original_suffix, original_size_bytes, original_width, original_height, created_at_ns)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(scope_id, id) DO NOTHING;

-- name: FindScopedFeishuImage :one
SELECT * FROM feishu_images WHERE scope_id = ? AND id = ?;

-- name: IncrementScopedFeishuImageUse :execrows
UPDATE feishu_images
SET use_count = use_count + 1,
    last_used_at_ns = CASE WHEN last_used_at_ns > sqlc.arg(used_at_ns) THEN last_used_at_ns ELSE sqlc.arg(used_at_ns) END
WHERE scope_id = sqlc.arg(scope_id) AND id = sqlc.arg(id);
