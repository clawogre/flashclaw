-- name: RegisterImage :exec
INSERT INTO images (id, sha1, suffix, size_bytes, width, height,
    original_sha1, original_suffix, original_size_bytes, original_width, original_height, created_at_ns)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO NOTHING;

-- name: FindImage :one
SELECT * FROM images WHERE id = ?;

-- name: IncrementImageUse :execrows
UPDATE images
SET use_count = use_count + 1,
    last_used_at_ns = CASE WHEN last_used_at_ns > sqlc.arg(used_at_ns) THEN last_used_at_ns ELSE sqlc.arg(used_at_ns) END
WHERE id = sqlc.arg(id);
