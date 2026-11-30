-- Version 3 was used by the reverted background tasks migration.

-- +goose Up
CREATE TABLE tool_rounds (
    id INTEGER PRIMARY KEY,
    turn_id INTEGER NOT NULL REFERENCES turns(id),
    input_bytes INTEGER NOT NULL CHECK (input_bytes >= 0),
    assistant_text TEXT NOT NULL
) STRICT;
CREATE INDEX tool_rounds_by_turn ON tool_rounds(turn_id, id);

CREATE TABLE tool_calls (
    round_id INTEGER NOT NULL REFERENCES tool_rounds(id),
    position INTEGER NOT NULL CHECK (position >= 0),
    call_id TEXT NOT NULL,
    name TEXT NOT NULL,
    arguments TEXT NOT NULL,
    result TEXT,
    PRIMARY KEY (round_id, position)
) STRICT, WITHOUT ROWID;

-- +goose Down
DROP TABLE tool_calls;
DROP TABLE tool_rounds;
