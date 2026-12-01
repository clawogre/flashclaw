-- +goose Up
CREATE TABLE telegram_group_trace_names (
    chat_id INTEGER PRIMARY KEY CHECK (chat_id < 0),
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 160)
) STRICT, WITHOUT ROWID;

-- +goose Down
DROP TABLE telegram_group_trace_names;
