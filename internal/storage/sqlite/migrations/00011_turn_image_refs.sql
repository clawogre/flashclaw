-- +goose Up
ALTER TABLE turns ADD COLUMN image_ids TEXT NOT NULL DEFAULT '[]'
    CHECK (json_valid(image_ids) AND json_type(image_ids) = 'array');

-- +goose Down
ALTER TABLE turns DROP COLUMN image_ids;
