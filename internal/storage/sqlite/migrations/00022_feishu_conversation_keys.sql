-- +goose Up
-- Reserve (0, -id) for Feishu conversations. Refuse to alias any preexisting session state.
CREATE TEMP TABLE feishu_key_migration_guard (occupied INTEGER CHECK (occupied = 0));
INSERT INTO feishu_key_migration_guard
SELECT EXISTS (SELECT 1 FROM turns WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM conversation_contexts WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM session_tickers WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM session_ticker_events WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM shell_jobs WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM context_epochs WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM telegram_media_groups WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM telegram_media_group_members WHERE chat_id = 0 AND thread_id < 0)
    OR EXISTS (SELECT 1 FROM topic_models WHERE chat_id = 0 AND thread_id < 0);
DROP TABLE feishu_key_migration_guard;

CREATE TABLE feishu_conversation_keys (
    id INTEGER PRIMARY KEY CHECK (id BETWEEN 1 AND 2147483647),
    app_id TEXT NOT NULL,
    user_open_id TEXT NOT NULL,
    chat_id TEXT NOT NULL,
    chat_kind TEXT NOT NULL CHECK (chat_kind IN ('p2p', 'group')),
    UNIQUE (app_id, user_open_id, chat_id, chat_kind)
) STRICT;

-- +goose Down
-- Retain allocated IDs once used so a subsequent upgrade cannot alias history.
CREATE TEMP TABLE feishu_key_migration_guard (occupied INTEGER CHECK (occupied = 0));
INSERT INTO feishu_key_migration_guard SELECT EXISTS (SELECT 1 FROM feishu_conversation_keys);
DROP TABLE feishu_key_migration_guard;
DROP TABLE feishu_conversation_keys;
