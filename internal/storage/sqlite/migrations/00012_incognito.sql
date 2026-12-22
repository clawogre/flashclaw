-- +goose Up
ALTER TABLE pending_inputs ADD COLUMN incognito_reset INTEGER NOT NULL DEFAULT 0;
CREATE INDEX pending_inputs_incognito_reset ON pending_inputs(conversation_id, id)
    WHERE incognito_reset=1 AND payload IS NOT NULL;

CREATE TABLE incognito_sessions (
    conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
    token TEXT NOT NULL,
    revision INTEGER NOT NULL DEFAULT 0,
    choices TEXT NOT NULL,
    prompt TEXT,
    request_id INTEGER NOT NULL DEFAULT 0
) STRICT;

-- +goose Down
DROP TABLE incognito_sessions;
DROP INDEX pending_inputs_incognito_reset;
ALTER TABLE pending_inputs DROP COLUMN incognito_reset;
