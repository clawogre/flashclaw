-- +goose Up
CREATE INDEX inbound_media_file_ref ON inbound_media (file_ref) WHERE file_ref IS NOT NULL;

-- +goose Down
DROP INDEX inbound_media_file_ref;
