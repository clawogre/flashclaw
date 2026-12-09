-- +goose Up
ALTER TABLE session_tickers ADD COLUMN command TEXT;
ALTER TABLE ticker_events ADD COLUMN command TEXT;
ALTER TABLE ticker_events ADD COLUMN command_result TEXT;

-- +goose Down
ALTER TABLE ticker_events DROP COLUMN command_result;
ALTER TABLE ticker_events DROP COLUMN command;
ALTER TABLE session_tickers DROP COLUMN command;
