-- +goose Up
DROP INDEX feishu_conversation_identity;
ALTER TABLE feishu_conversation_keys DROP COLUMN memory_identity;

-- +goose Down
-- The original directory names and source identities cannot be reconstructed.
CREATE TEMP TABLE feishu_identity_downgrade_guard (restorable INTEGER CONSTRAINT feishu_identity_downgrade_requires_backup CHECK (restorable = 1));
INSERT INTO feishu_identity_downgrade_guard VALUES (0);
