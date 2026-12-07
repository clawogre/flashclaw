-- +goose Up
CREATE TABLE restart_recovery (
    conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
    message_id TEXT NOT NULL,
    displayed_text TEXT NOT NULL
) STRICT;

-- +goose Down
DROP TABLE restart_recovery;
