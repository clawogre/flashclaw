-- +goose Up
CREATE TABLE session_tickers_new (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    name TEXT NOT NULL CHECK (name <> ''),
    description TEXT NOT NULL CHECK (description <> ''),
    interval_ns INTEGER NOT NULL CHECK (interval_ns BETWEEN 30000000000 AND 2592000000000000 AND interval_ns % 1000000000 = 0),
    next_at INTEGER NOT NULL,
    expires_at INTEGER,
    command TEXT,
    origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0),
    PRIMARY KEY (conversation_id,name)
) STRICT, WITHOUT ROWID;
INSERT INTO session_tickers_new (conversation_id,name,description,interval_ns,next_at,expires_at,command,origin_turn_id)
SELECT conversation_id,name,description,interval_ns,next_at,expires_at,command,origin_turn_id FROM session_tickers;
DROP TABLE session_tickers;
ALTER TABLE session_tickers_new RENAME TO session_tickers;
CREATE INDEX session_tickers_due ON session_tickers(next_at,conversation_id,name);

-- +goose Down
-- Refuse to downgrade newer schedules rather than silently rounding or dropping them.
CREATE TABLE session_tickers_new (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    name TEXT NOT NULL CHECK (name <> ''),
    description TEXT NOT NULL CHECK (description <> ''),
    interval_ns INTEGER NOT NULL CHECK (interval_ns BETWEEN 180000000000 AND 2592000000000000 AND interval_ns % 60000000000 = 0),
    next_at INTEGER NOT NULL,
    expires_at INTEGER,
    command TEXT,
    origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0),
    PRIMARY KEY (conversation_id,name)
) STRICT, WITHOUT ROWID;
INSERT INTO session_tickers_new (conversation_id,name,description,interval_ns,next_at,expires_at,command,origin_turn_id)
SELECT conversation_id,name,description,interval_ns,next_at,expires_at,command,origin_turn_id FROM session_tickers;
DROP TABLE session_tickers;
ALTER TABLE session_tickers_new RENAME TO session_tickers;
CREATE INDEX session_tickers_due ON session_tickers(next_at,conversation_id,name);
