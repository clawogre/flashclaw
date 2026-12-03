-- +goose Up
ALTER TABLE conversation_contexts ADD COLUMN routing_session_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE conversation_contexts DROP COLUMN routing_session_id;
