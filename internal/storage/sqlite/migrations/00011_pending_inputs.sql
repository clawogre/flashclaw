-- +goose Up
-- A pending row is an accepted native input, never a tool call or a model response.
CREATE TABLE pending_inputs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    conversation_id INTEGER NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
    native_key TEXT NOT NULL,
    -- NULL retains the recent native delivery key, not the message body.
    payload BLOB CHECK(payload IS NULL OR length(payload) > 0),
    UNIQUE(conversation_id, native_key)
) STRICT;
CREATE INDEX pending_inputs_fifo ON pending_inputs(conversation_id, id);

-- +goose Down
DROP TABLE pending_inputs;
