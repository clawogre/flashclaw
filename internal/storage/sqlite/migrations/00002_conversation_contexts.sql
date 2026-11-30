-- +goose Up
CREATE TABLE conversation_contexts (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    through_id INTEGER NOT NULL CHECK (through_id >= 0),
    summary TEXT NOT NULL,
    PRIMARY KEY (chat_id, thread_id)
) STRICT, WITHOUT ROWID;

-- +goose Down
DROP TABLE conversation_contexts;
