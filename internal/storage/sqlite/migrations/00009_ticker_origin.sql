-- +goose Up
ALTER TABLE session_tickers ADD COLUMN origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0);
ALTER TABLE ticker_events ADD COLUMN origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0);

-- +goose Down
ALTER TABLE ticker_events DROP COLUMN origin_turn_id;
ALTER TABLE session_tickers DROP COLUMN origin_turn_id;
