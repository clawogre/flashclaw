-- +goose Up
CREATE TABLE session_tickers (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    name TEXT NOT NULL,
    description TEXT NOT NULL,
    interval_ns INTEGER NOT NULL CHECK (interval_ns >= 300000000000),
    expires_at INTEGER NOT NULL,
    next_at INTEGER NOT NULL,
    PRIMARY KEY (chat_id, thread_id, name)
) STRICT, WITHOUT ROWID;
CREATE INDEX session_tickers_by_deadline ON session_tickers(chat_id, next_at, thread_id, name);

CREATE TABLE session_ticker_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    name TEXT NOT NULL,
    description TEXT NOT NULL,
    scheduled_at INTEGER NOT NULL,
    announced INTEGER NOT NULL DEFAULT 0 CHECK (announced IN (0, 1))
) STRICT;
CREATE INDEX session_ticker_events_unannounced ON session_ticker_events(chat_id, thread_id, id) WHERE announced = 0;
CREATE INDEX session_ticker_events_by_deadline ON session_ticker_events(chat_id, thread_id, scheduled_at, id);

-- +goose Down
DROP TABLE session_ticker_events;
DROP TABLE session_tickers;
