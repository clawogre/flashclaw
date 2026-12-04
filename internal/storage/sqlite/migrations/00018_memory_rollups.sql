-- +goose Up
CREATE TABLE memory_rollup_activation (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    first_day TEXT NOT NULL,
    first_week TEXT NOT NULL
) STRICT;

CREATE TABLE memory_rollup_sources (
    kind TEXT NOT NULL CHECK (kind IN ('week', 'month')),
    source TEXT NOT NULL,
    PRIMARY KEY (kind, source)
) STRICT, WITHOUT ROWID;

-- +goose Down
DROP TABLE memory_rollup_sources;
DROP TABLE memory_rollup_activation;
