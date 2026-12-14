-- +goose Up
ALTER TABLE restart_recovery ADD COLUMN interrupted_turn_row_id INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_turn_row_id >= 0);
ALTER TABLE restart_recovery ADD COLUMN interrupted_generation INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_generation >= 0);

ALTER TABLE turns ADD COLUMN generation INTEGER CHECK (generation >= 0);

-- A conversation that never reset, or a row in the currently owned epoch,
-- has known provenance. Do not guess the generation of older archived rows.
UPDATE turns SET generation = (
    SELECT c.generation FROM conversations c WHERE c.id = turns.conversation_id
)
WHERE EXISTS (
    SELECT 1 FROM conversations c JOIN context_epochs e ON e.conversation_id = c.id AND e.closed_at IS NULL
    WHERE c.id = turns.conversation_id AND (c.generation = 0 OR turns.id > e.owned_after_turn_id)
);

-- +goose Down
ALTER TABLE turns DROP COLUMN generation;
ALTER TABLE restart_recovery DROP COLUMN interrupted_generation;
ALTER TABLE restart_recovery DROP COLUMN interrupted_turn_row_id;
