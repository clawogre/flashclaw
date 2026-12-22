-- +goose Up
CREATE TABLE incognito_sessions (
    conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
    token TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 0,
    choices TEXT NOT NULL,
    prompt TEXT
) STRICT;

-- +goose Down
DROP TABLE incognito_sessions;
