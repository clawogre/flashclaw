package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// RestartCandidates returns only marked conversations for the connection.
func (c *Channels) RestartCandidates(ctx context.Context, connection Identity, authorize Authorize) ([]Identity, error) {
	var candidates []Identity
	var cursor int64
	for {
		rows, err := c.store.readQueries.ListRestartRecovery(ctx, db.ListRestartRecoveryParams{
			Channel: connection.Channel, ConnectorKey: connection.Connector, PrincipalKey: connection.Principal, AfterID: cursor,
		})
		if err != nil {
			return nil, fmt.Errorf("list restart recovery: %w", err)
		}
		if len(rows) == 0 {
			return candidates, nil
		}
		for _, row := range rows {
			cursor = row.ID
			identity := connection
			identity.ChatKind, identity.Chat, identity.Thread = row.ChatKind, row.ExternalChatKey, row.ExternalThreadKey
			if err := authorize(ctx, identity); err == nil {
				candidates = append(candidates, identity)
			} else if !errors.Is(err, ErrNotFound) {
				return nil, fmt.Errorf("authorize restart candidate: %w", err)
			}
		}
	}
}

// RestartRecovery binds marker operations to the existing authorization and
// native identity. Resolve on save also covers accepted work dropped before
// its worker could bind a session.
func (c *Channels) RestartRecovery(identity Identity, authorize Authorize) *conversation.Recovery {
	return &conversation.Recovery{
		LogScope: []zap.Field{zap.String("channel", identity.Channel), zap.String("connector_id", identity.Connector),
			zap.String("principal_id", identity.Principal), zap.String("chat_kind", identity.ChatKind),
			zap.String("chat_id", identity.Chat), zap.String("thread_id", identity.Thread)},
		Save: func(ctx context.Context, progress conversation.RecoveryProgress) error {
			scope, err := c.store.Lookup(ctx, identity, authorize)
			if errors.Is(err, ErrNotFound) {
				scope, err = c.store.Resolve(ctx, identity, nil, authorize)
			}
			if err != nil {
				return err
			}
			err = c.store.write(ctx, func(q *db.Queries) error {
				params := db.SaveRestartRecoveryParams{
					ConversationID: scope.id, MessageID: progress.MessageID, DisplayedText: progress.Text,
				}
				if progress.InterruptedTurnRowID > 0 {
					generation, err := q.FindRestartOrigin(ctx, db.FindRestartOriginParams{
						ConversationID: scope.id, TurnRowID: progress.InterruptedTurnRowID,
					})
					if err == nil {
						params.InterruptedTurnRowID = progress.InterruptedTurnRowID
						params.InterruptedGeneration = generation
					} else if !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
				return q.SaveRestartRecovery(ctx, params)
			})
			if err != nil {
				return fmt.Errorf("save restart recovery: %w", err)
			}
			return nil
		},
		RecordProgress: func(ctx context.Context, progress conversation.RecoveryProgress) error {
			scope, err := c.store.Lookup(ctx, identity, authorize)
			if err != nil {
				return err
			}
			if err := c.store.queries.RecordRestartProgress(ctx, db.RecordRestartProgressParams{
				ConversationID: scope.id, MessageID: progress.MessageID, DisplayedText: progress.Text,
			}); err != nil {
				return fmt.Errorf("record restart progress: %w", err)
			}
			return nil
		},
		Claim: func(ctx context.Context) (conversation.RecoveryProgress, bool, error) {
			scope, err := c.store.Lookup(ctx, identity, authorize)
			if err != nil {
				return conversation.RecoveryProgress{}, false, err
			}
			var progress conversation.RecoveryProgress
			var claimed bool
			err = c.store.write(ctx, func(q *db.Queries) error {
				row, err := q.ClaimRestartRecovery(ctx, scope.id)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				if err != nil {
					return err
				}
				progress = conversation.RecoveryProgress{MessageID: row.MessageID, Text: row.DisplayedText}
				if row.InterruptedTurnRowID > 0 {
					generation, err := q.FindRestartOrigin(ctx, db.FindRestartOriginParams{
						ConversationID: scope.id, TurnRowID: row.InterruptedTurnRowID,
					})
					if err == nil && generation == row.InterruptedGeneration {
						progress.InterruptedTurnRowID = row.InterruptedTurnRowID
						progress.InterruptedGeneration = generation
						original, err := restartShellOrigin(ctx, q, scope.id, row.InterruptedTurnRowID, generation)
						if err != nil {
							return err
						}
						if original != 0 {
							progress.InterruptedTurnRowID = original
						}
					} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
				claimed = true
				return nil
			})
			if err != nil {
				return conversation.RecoveryProgress{}, false, fmt.Errorf("claim restart recovery: %w", err)
			}
			return progress, claimed, nil
		},
	}
}

// restartShellOrigin follows the original job only when all events in an
// independent completion turn point to the same earlier, still-owned turn.
// Native event snapshots, not user message bodies, carry the IDs.
func restartShellOrigin(ctx context.Context, q *db.Queries, conversationID, interrupted, generation int64) (int64, error) {
	snapshots, err := q.ListRestartShellEventSnapshots(ctx, db.ListRestartShellEventSnapshotsParams{
		ConversationID: conversationID, TurnRowID: interrupted,
	})
	if err != nil {
		return 0, err
	}
	var origin int64
	for _, snapshot := range snapshots {
		var claimed struct {
			Events []conversation.ShellCompletion `json:"events"`
		}
		if json.Unmarshal([]byte(snapshot), &claimed) != nil || len(claimed.Events) == 0 {
			return 0, nil
		}
		for _, event := range claimed.Events {
			id, err := q.GetClaimedShellOrigin(ctx, db.GetClaimedShellOriginParams{
				ConversationID: conversationID, Generation: generation, JobID: event.ID,
			})
			if errors.Is(err, sql.ErrNoRows) {
				return 0, nil
			}
			if err != nil {
				return 0, err
			}
			if id <= 0 || id >= interrupted || (origin != 0 && origin != id) {
				return 0, nil
			}
			origin = id
		}
	}
	if origin == 0 {
		return 0, nil
	}
	verified, err := q.FindRestartOrigin(ctx, db.FindRestartOriginParams{ConversationID: conversationID, TurnRowID: origin})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && verified != generation) {
		return 0, nil
	}
	return origin, err
}
