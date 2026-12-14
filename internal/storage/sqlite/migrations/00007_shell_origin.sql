-- +goose Up
ALTER TABLE shell_jobs ADD COLUMN origin_turn_id INTEGER NOT NULL DEFAULT 0 CHECK (origin_turn_id >= 0);

-- +goose Down
ALTER TABLE shell_jobs DROP COLUMN origin_turn_id;
