-- +goose Up
ALTER TABLE session_ticker_events ADD COLUMN last_trigger INTEGER NOT NULL DEFAULT 0 CHECK (last_trigger IN (0, 1));
ALTER TABLE shell_jobs ADD COLUMN name TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE shell_jobs DROP COLUMN name;
ALTER TABLE session_ticker_events DROP COLUMN last_trigger;
