-- +goose Up
CREATE TABLE session_tickers_rebuilt (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    name TEXT NOT NULL,
    description TEXT NOT NULL,
    interval_ns INTEGER NOT NULL CHECK (interval_ns >= 180000000000),
    expires_at INTEGER,
    next_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, thread_id, name)
) STRICT, WITHOUT ROWID;
INSERT INTO session_tickers_rebuilt (chat_id, thread_id, name, description, interval_ns, expires_at, next_at)
SELECT chat_id, thread_id, name, description, interval_ns, expires_at, next_at FROM session_tickers;
DROP TABLE session_tickers;
ALTER TABLE session_tickers_rebuilt RENAME TO session_tickers;
CREATE INDEX session_tickers_by_deadline ON session_tickers(chat_id, next_at, thread_id, name);

-- +goose Down
-- The copy fails if any permanent timer would violate the restored NOT NULL constraint.
CREATE TABLE session_tickers_rebuilt (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    name TEXT NOT NULL,
    description TEXT NOT NULL,
    interval_ns INTEGER NOT NULL CHECK (interval_ns >= 180000000000),
    expires_at INTEGER NOT NULL,
    next_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, thread_id, name)
) STRICT, WITHOUT ROWID;
INSERT INTO session_tickers_rebuilt (chat_id, thread_id, name, description, interval_ns, expires_at, next_at)
SELECT chat_id, thread_id, name, description, interval_ns, expires_at, next_at FROM session_tickers;
DROP TABLE session_tickers;
ALTER TABLE session_tickers_rebuilt RENAME TO session_tickers;
CREATE INDEX session_tickers_by_deadline ON session_tickers(chat_id, next_at, thread_id, name);
