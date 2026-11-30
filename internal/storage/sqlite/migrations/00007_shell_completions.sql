-- +goose Up
ALTER TABLE shell_jobs ADD COLUMN completion_pending INTEGER NOT NULL DEFAULT 0
    CHECK (completion_pending IN (0, 1) AND (completion_pending = 0 OR state = 'exited'));

CREATE INDEX shell_jobs_pending_completions ON shell_jobs(chat_id, thread_id, generation, id)
    WHERE completion_pending = 1;

-- +goose Down
DROP INDEX shell_jobs_pending_completions;
ALTER TABLE shell_jobs DROP COLUMN completion_pending;
