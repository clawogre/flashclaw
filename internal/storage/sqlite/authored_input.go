package sqlite

import (
	"context"
	"encoding/json"
	"fmt"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// AuthoredInputsForTurn reads only the provenance recorded by native ingress
// for the given row, never references or rendered text from the transcript.
// The caller must independently establish that the row is the task's origin.
func (h *TextHistory) AuthoredInputsForTurn(ctx context.Context, scope conversation.ShellJobScope, id int64) ([]conversation.AuthoredInput, error) {
	if err := h.check(ctx, scope.Key); err != nil {
		return nil, err
	}
	rows, err := h.store.readQueries.ListAuthoredTurnInputs(ctx, db.ListAuthoredTurnInputsParams{
		ConversationID: h.scope.id, TurnID: id, Generation: scope.Generation,
	})
	if err != nil {
		return nil, fmt.Errorf("read authored turn inputs: %w", err)
	}
	var out []conversation.AuthoredInput
	for _, row := range rows {
		var source conversation.AuthoredInput
		if err := json.Unmarshal([]byte(row), &source); err != nil {
			return nil, fmt.Errorf("decode stored authored input: %w", err)
		}
		if source.Incomplete {
			return nil, ErrConflict
		}
		if source.Bounded() == nil {
			return nil, fmt.Errorf("invalid stored authored input")
		}
		out = append(out, source)
	}
	return out, nil
}

// HasNewerAuthoredInput includes later user input with incomplete provenance.
// Absence of a bounded request never proves there was no newer correction.
func (h *TextHistory) HasNewerAuthoredInput(ctx context.Context, key conversation.Key, origin int64) (bool, error) {
	if err := h.check(ctx, key); err != nil {
		return false, err
	}
	found, err := h.store.readQueries.HasNewerAuthoredInput(ctx, db.HasNewerAuthoredInputParams{ConversationID: h.scope.id, OriginTurnID: origin})
	return found != 0, err
}

// HasOtherNewerAuthoredInput ignores only the active turn that saved a user
// batch for this provider. All other later user messages still fence delivery.
func (h *TextHistory) HasOtherNewerAuthoredInput(ctx context.Context, key conversation.Key, origin, evaluated int64) (bool, error) {
	if err := h.check(ctx, key); err != nil {
		return false, err
	}
	found, err := h.store.readQueries.HasOtherNewerAuthoredInput(ctx, db.HasOtherNewerAuthoredInputParams{
		ConversationID: h.scope.id, OriginTurnID: origin, EvaluatedTurnID: evaluated,
	})
	return found != 0, err
}

// LaterDeliveryInputs returns the full ordered batch after a verified origin.
// Missing authorship, an unfinished turn, or a batch that cannot fit in the
// evidence budget makes the entire review unavailable rather than returning
// a partial view. The caller may exclude only its own already-evaluated row.
func (h *TextHistory) LaterDeliveryInputs(ctx context.Context, scope conversation.ShellJobScope, origin, evaluated int64) ([]conversation.LaterDeliveryInput, error) {
	if err := h.check(ctx, scope.Key); err != nil {
		return nil, err
	}
	if origin <= 0 || (evaluated != 0 && evaluated <= origin) {
		return nil, ErrNotFound
	}
	// These bound the evidence shown to the model, not attachments or uploads.
	const maxRows, maxBytes = 16, 8 << 10
	rows, err := h.store.readQueries.ListLaterDeliveryInputs(ctx, db.ListLaterDeliveryInputsParams{
		ConversationID: h.scope.id, Generation: scope.Generation, OriginTurnID: origin, EvaluatedTurnID: evaluated, MaxRows: maxRows + 1,
	})
	if err != nil {
		return nil, fmt.Errorf("read later delivery inputs: %w", err)
	}
	generation, err := h.store.readQueries.GetGeneration(ctx, h.scope.id)
	if err != nil {
		return nil, fmt.Errorf("read generation for delivery review: %w", err)
	}
	if generation != scope.Generation || len(rows) > maxRows {
		return nil, ErrConflict
	}
	var out []conversation.LaterDeliveryInput
	var size int
	for _, row := range rows {
		var source conversation.AuthoredInput
		if row.Generation != scope.Generation || (row.State != "answered" && row.State != "silent") ||
			json.Unmarshal([]byte(row.Authored), &source) != nil || source.Bounded() == nil {
			return nil, ErrConflict
		}
		size += len(source.Text) + len(source.MessageID)
		if size > maxBytes {
			return nil, ErrConflict
		}
		out = append(out, conversation.LaterDeliveryInput{TurnID: row.TurnID, Step: row.Seq, Authored: source})
	}
	return out, nil
}
