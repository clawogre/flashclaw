-- +goose Up
CREATE TABLE context_epochs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    base_through_id INTEGER NOT NULL CHECK (base_through_id >= 0),
    owned_after_id INTEGER NOT NULL CHECK (owned_after_id >= base_through_id),
    current_version INTEGER NOT NULL CHECK (current_version >= owned_after_id),
    memory_version INTEGER NOT NULL CHECK (memory_version BETWEEN owned_after_id AND current_version),
    summary TEXT NOT NULL,
    active INTEGER NOT NULL CHECK (active IN (0,1))
) STRICT;
CREATE UNIQUE INDEX context_epochs_active ON context_epochs(chat_id, thread_id) WHERE active = 1;

CREATE TABLE memory_reply_targets (
    turn_id INTEGER PRIMARY KEY REFERENCES turns(id) ON DELETE CASCADE,
    body TEXT NOT NULL
) STRICT;

-- +goose Down
DROP TABLE memory_reply_targets;
DROP TABLE context_epochs;
