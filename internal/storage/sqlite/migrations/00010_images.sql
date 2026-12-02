-- +goose Up
CREATE TABLE images (
    id TEXT PRIMARY KEY NOT NULL CHECK (id = sha1 || suffix),
    sha1 TEXT NOT NULL CHECK (length(sha1) = 40 AND sha1 NOT GLOB '*[^0-9a-f]*'),
    suffix TEXT NOT NULL CHECK (suffix IN ('.jpg', '.png', '.webp', '.gif')),
    size_bytes INTEGER NOT NULL CHECK (size_bytes BETWEEN 1 AND 5000000),
    width INTEGER NOT NULL CHECK (width BETWEEN 1 AND 8192),
    height INTEGER NOT NULL CHECK (height BETWEEN 1 AND 8192 AND width * height <= 16000000),
    original_sha1 TEXT NOT NULL CHECK (length(original_sha1) = 40 AND original_sha1 NOT GLOB '*[^0-9a-f]*'),
    original_suffix TEXT NOT NULL CHECK (original_suffix IN ('.jpg', '.png', '.webp', '.gif')),
    original_size_bytes INTEGER NOT NULL CHECK (original_size_bytes > 0),
    original_width INTEGER NOT NULL CHECK (original_width > 0),
    original_height INTEGER NOT NULL CHECK (original_height > 0),
    created_at_ns INTEGER NOT NULL,
    use_count INTEGER NOT NULL DEFAULT 0 CHECK (use_count >= 0),
    last_used_at_ns INTEGER
) STRICT;

-- +goose Down
DROP TABLE images;
