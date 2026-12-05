-- +goose Up
ALTER TABLE feishu_conversation_keys ADD COLUMN memory_identity TEXT NOT NULL DEFAULT '';
UPDATE feishu_conversation_keys SET memory_identity = lower(hex(randomblob(32)));
ALTER TABLE feishu_conversation_keys ADD COLUMN memory_cursor INTEGER NOT NULL DEFAULT 0 CHECK (memory_cursor >= 0);
CREATE UNIQUE INDEX feishu_conversation_identity ON feishu_conversation_keys (memory_identity);
CREATE INDEX feishu_conversation_actor ON feishu_conversation_keys (app_id, user_open_id, id);
CREATE INDEX context_epochs_pending_scope ON context_epochs (chat_id, thread_id, id) WHERE current_version > memory_version;

CREATE TABLE feishu_images (
    scope_id INTEGER NOT NULL REFERENCES feishu_conversation_keys(id),
    id TEXT NOT NULL CHECK (id = sha1 || suffix),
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
    last_used_at_ns INTEGER,
    PRIMARY KEY (scope_id, id)
) STRICT;

-- +goose Down
DROP TABLE feishu_images;
DROP INDEX context_epochs_pending_scope;
DROP INDEX feishu_conversation_actor;
DROP INDEX feishu_conversation_identity;
ALTER TABLE feishu_conversation_keys DROP COLUMN memory_cursor;
ALTER TABLE feishu_conversation_keys DROP COLUMN memory_identity;
