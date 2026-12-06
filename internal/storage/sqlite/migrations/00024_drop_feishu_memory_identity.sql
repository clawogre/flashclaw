-- +goose Up
DROP INDEX feishu_conversation_identity;
ALTER TABLE feishu_conversation_keys DROP COLUMN memory_identity;

-- +goose Down
-- Deleted source identities cannot be restored; only an empty mapping table can roll back.
CREATE TEMP TABLE feishu_identity_downgrade_guard (
    occupied INTEGER CONSTRAINT feishu_identity_downgrade_requires_backup CHECK (occupied = 0)
);
INSERT INTO feishu_identity_downgrade_guard SELECT EXISTS (SELECT 1 FROM feishu_conversation_keys);
DROP TABLE feishu_identity_downgrade_guard;
ALTER TABLE feishu_conversation_keys ADD COLUMN memory_identity TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX feishu_conversation_identity ON feishu_conversation_keys (memory_identity);
