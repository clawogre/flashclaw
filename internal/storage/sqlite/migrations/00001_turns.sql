-- +goose Up
CREATE TABLE turns (
    id INTEGER PRIMARY KEY,
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    user_text TEXT NOT NULL,
    assistant_text TEXT NOT NULL
) STRICT;
CREATE INDEX turns_by_conversation ON turns(chat_id, thread_id, id DESC);

-- +goose Down
DROP TABLE turns;
