-- +goose Up
CREATE TABLE telegram_artifact_attempts (
    conversation_id INTEGER NOT NULL REFERENCES conversations(id),
    source_message_id INTEGER NOT NULL CHECK (source_message_id > 0),
    PRIMARY KEY (conversation_id, source_message_id)
) STRICT, WITHOUT ROWID;

-- When upgrading a version that already recorded native sources, existing
-- turns might have sent attachments before attempts were recorded.
INSERT OR IGNORE INTO telegram_artifact_attempts (conversation_id, source_message_id)
SELECT t.conversation_id, CAST(json_extract(i.input_metadata, '$.authored.message_id') AS INTEGER)
FROM turns t JOIN turn_steps i ON i.turn_id=t.id
JOIN conversations c ON c.id=t.conversation_id JOIN channel_chats h ON h.id=c.chat_id
WHERE h.channel='telegram' AND i.input_source='user'
  AND CAST(json_extract(i.input_metadata, '$.authored.message_id') AS INTEGER)>0;

-- +goose Down
DROP TABLE telegram_artifact_attempts;
