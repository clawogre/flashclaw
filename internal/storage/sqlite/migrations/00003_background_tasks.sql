-- +goose Up
CREATE TABLE background_tasks (
    id INTEGER PRIMARY KEY,
    chat_id INTEGER NOT NULL CHECK (chat_id <> 0),
    thread_id INTEGER NOT NULL CHECK (thread_id = 0 OR thread_id > 1),
    user_id INTEGER NOT NULL CHECK (user_id > 0),
    message_id INTEGER NOT NULL CHECK (message_id > 0),
    description TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'succeeded', 'failed', 'canceled', 'interrupted')),
    step TEXT NOT NULL DEFAULT '',
    cancel_requested INTEGER NOT NULL DEFAULT 0 CHECK (cancel_requested IN (0, 1)),
    diagnostic TEXT NOT NULL DEFAULT '',
    exit_code INTEGER NOT NULL DEFAULT 0,
    result_url TEXT NOT NULL DEFAULT '',
    notification TEXT NOT NULL DEFAULT 'none' CHECK (notification IN ('none', 'pending', 'attempting', 'sent')),
    CHECK ((status IN ('queued', 'running')) = (notification = 'none')),
    CHECK (cancel_requested = 0 OR status = 'running'),
    UNIQUE (chat_id, user_id, thread_id, message_id)
) STRICT;
CREATE INDEX background_tasks_by_topic ON background_tasks(chat_id, user_id, thread_id, id DESC);
CREATE INDEX background_tasks_active ON background_tasks(chat_id, user_id) WHERE status IN ('queued', 'running');
CREATE INDEX background_tasks_pending_notification ON background_tasks(chat_id, user_id, id) WHERE notification = 'pending';

-- +goose Down
DROP TABLE background_tasks;
