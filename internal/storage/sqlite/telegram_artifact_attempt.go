package sqlite

import (
	"context"
	"errors"
	"slices"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

var ErrTelegramArtifactAttemptExists = errors.New("Telegram attachment delivery already registered or conversation changed")

// ClaimTelegramArtifactAttempt records all source messages atomically before
// a Telegram upload. Even if the receipt is lost, they cannot trigger replay.
func (h *TextHistory) ClaimTelegramArtifactAttempt(ctx context.Context, scope conversation.ShellJobScope, ids []int64) error {
	if err := h.check(ctx, scope.Key); err != nil {
		return err
	}
	if len(ids) == 0 {
		return ErrNotFound
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return h.store.write(ctx, func(q *db.Queries) error {
		for _, id := range slices.Compact(ids) {
			if id <= 0 {
				return ErrNotFound
			}
			inserted, err := q.ClaimTelegramArtifactAttempt(ctx, db.ClaimTelegramArtifactAttemptParams{
				ConversationID: h.scope.id, Generation: scope.Generation, SourceMessageID: id,
			})
			if err != nil {
				return err
			}
			if inserted != 1 {
				return ErrTelegramArtifactAttemptExists
			}
		}
		return nil
	})
}
