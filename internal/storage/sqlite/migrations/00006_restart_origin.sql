-- +goose Up
ALTER TABLE restart_recovery ADD COLUMN interrupted_turn_row_id INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_turn_row_id >= 0);
ALTER TABLE restart_recovery ADD COLUMN interrupted_generation INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_generation >= 0);

-- +goose Down
ALTER TABLE restart_recovery DROP COLUMN interrupted_generation;
ALTER TABLE restart_recovery DROP COLUMN interrupted_turn_row_id;
