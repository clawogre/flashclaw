-- +goose Up
ALTER TABLE turns ADD COLUMN memory_excluded INTEGER NOT NULL DEFAULT 0 CHECK (memory_excluded IN (0, 1));

CREATE TABLE feishu_daily_commits (
    epoch_id INTEGER PRIMARY KEY REFERENCES context_epochs(id) ON DELETE CASCADE,
    day TEXT NOT NULL
) STRICT;

-- +goose Down
DROP TABLE feishu_daily_commits;
ALTER TABLE turns DROP COLUMN memory_excluded;
