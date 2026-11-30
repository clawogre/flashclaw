-- +goose Up
ALTER TABLE conversation_contexts ADD COLUMN shell_generation INTEGER NOT NULL DEFAULT 0 CHECK (shell_generation >= 0);

CREATE TABLE shell_jobs (
    id TEXT PRIMARY KEY,
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    generation INTEGER NOT NULL CHECK (generation >= 0),
    state TEXT NOT NULL DEFAULT 'running' CHECK (state IN (
        'running', 'exited', 'failed_to_start', 'failed_to_wait', 'interrupted_by_restart', 'interrupted_by_reset'
    )),
    exit_code INTEGER,
    stdout BLOB NOT NULL DEFAULT X'' CHECK (length(stdout) <= 16384),
    stderr BLOB NOT NULL DEFAULT X'' CHECK (length(stderr) <= 16384),
    truncated INTEGER NOT NULL DEFAULT 0 CHECK (truncated IN (0, 1)),
    CHECK (state != 'exited' OR exit_code IS NOT NULL),
    CHECK (state != 'running' OR exit_code IS NULL)
) STRICT, WITHOUT ROWID;
CREATE INDEX shell_jobs_running_by_chat ON shell_jobs(chat_id) WHERE state = 'running';

-- +goose Down
DROP TABLE shell_jobs;
ALTER TABLE conversation_contexts DROP COLUMN shell_generation;
