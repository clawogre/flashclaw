-- +goose Up
ALTER TABLE tool_calls ADD COLUMN erased_at INTEGER;
CREATE INDEX tool_calls_not_erased ON tool_calls(turn_id,step_seq,position) WHERE erased_at IS NULL;

-- +goose Down
DROP INDEX tool_calls_not_erased;
ALTER TABLE tool_calls DROP COLUMN erased_at;
