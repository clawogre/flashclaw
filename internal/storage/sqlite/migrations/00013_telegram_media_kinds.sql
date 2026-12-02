-- +goose Up
ALTER TABLE telegram_media_group_members ADD COLUMN member_kind TEXT NOT NULL DEFAULT ''
    CHECK (member_kind IN ('', 'photo', 'document', 'video', 'video_note'));
ALTER TABLE telegram_media_group_members ADD COLUMN caption TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE telegram_media_group_members DROP COLUMN caption;
ALTER TABLE telegram_media_group_members DROP COLUMN member_kind;
