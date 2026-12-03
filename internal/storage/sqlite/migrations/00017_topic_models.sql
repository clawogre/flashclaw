-- +goose Up
CREATE TABLE topic_models (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    model_ref TEXT NOT NULL CHECK (model_ref <> ''),
    PRIMARY KEY (chat_id, thread_id)
) STRICT, WITHOUT ROWID;

-- +goose Down
DROP TABLE topic_models;
