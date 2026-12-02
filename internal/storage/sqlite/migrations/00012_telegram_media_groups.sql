-- +goose Up
CREATE TABLE telegram_media_groups (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    group_id TEXT NOT NULL,
    user_id INTEGER NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('photo', 'document')),
    PRIMARY KEY (chat_id, thread_id, group_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE telegram_media_group_members (
    chat_id INTEGER NOT NULL,
    thread_id INTEGER NOT NULL,
    group_id TEXT NOT NULL,
    message_id INTEGER NOT NULL,
    reference TEXT NOT NULL,
    PRIMARY KEY (chat_id, thread_id, message_id),
    FOREIGN KEY (chat_id, thread_id, group_id) REFERENCES telegram_media_groups(chat_id, thread_id, group_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX telegram_group_members_by_group ON telegram_media_group_members(chat_id, thread_id, group_id, message_id);

ALTER TABLE turns ADD COLUMN image_group_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE turns DROP COLUMN image_group_id;
DROP TABLE telegram_media_group_members;
DROP TABLE telegram_media_groups;
