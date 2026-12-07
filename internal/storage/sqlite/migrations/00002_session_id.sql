-- +goose Up
ALTER TABLE conversations RENAME COLUMN routing_session_id TO session_id;

-- +goose Down
ALTER TABLE conversations RENAME COLUMN session_id TO routing_session_id;
