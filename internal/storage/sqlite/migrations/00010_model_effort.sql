-- +goose Up
ALTER TABLE conversations ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT 'default';

-- +goose Down
ALTER TABLE conversations DROP COLUMN reasoning_effort;
