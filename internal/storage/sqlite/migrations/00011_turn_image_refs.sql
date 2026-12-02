-- +goose Up
-- A URL in plaintext is not necessarily an attached image.
ALTER TABLE turns ADD COLUMN has_initial_image INTEGER NOT NULL DEFAULT 0 CHECK (has_initial_image IN (0, 1));

-- +goose Down
ALTER TABLE turns DROP COLUMN has_initial_image;
