-- +goose Up
CREATE TABLE feishu_memory_sources (
    chat_digest TEXT PRIMARY KEY,
    identity TEXT NOT NULL,
    is_group INTEGER NOT NULL CHECK (is_group IN (0, 1)),
    last_epoch INTEGER NOT NULL DEFAULT 0
) STRICT, WITHOUT ROWID;

CREATE INDEX context_epochs_pending_memory ON context_epochs (id)
WHERE current_version > memory_version;

-- +goose Down
DROP INDEX context_epochs_pending_memory;
DROP TABLE feishu_memory_sources;
