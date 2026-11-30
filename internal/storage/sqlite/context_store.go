package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

var _ conversation.ContextStore = (*Store)(nil)

func (s *Store) LoadContext(ctx context.Context, key conversation.Key) (conversation.ContextState, error) {
	row, err := s.q.LoadContext(ctx, db.LoadContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err != nil {
		return conversation.ContextState{}, fmt.Errorf("load context: %w", err)
	}
	return conversation.ContextState{ThroughID: row.ThroughID, Summary: row.Summary, LastID: row.LastID}, nil
}

func (s *Store) OldestTurns(ctx context.Context, key conversation.Key, afterID, lastID int64, limit int) ([]conversation.StoredTurn, error) {
	if limit <= 0 {
		return nil, errors.New("positive history limit required")
	}
	rows, err := s.q.ListOldestTurns(ctx, db.ListOldestTurnsParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AfterID: afterID, ThroughID: lastID, TurnLimit: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list oldest turns: %w", err)
	}
	turns := make([]conversation.StoredTurn, 0, len(rows))
	for _, row := range rows {
		turns = append(turns, conversation.StoredTurn{ID: row.ID, Turn: conversation.Turn{User: row.UserText, Assistant: row.AssistantText}})
	}
	return turns, nil
}

func (s *Store) NewestTurns(ctx context.Context, key conversation.Key, afterID, lastID int64, limit int) ([]conversation.StoredTurn, error) {
	if limit <= 0 {
		return nil, errors.New("positive history limit required")
	}
	rows, err := s.q.ListNewestTurns(ctx, db.ListNewestTurnsParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AfterID: afterID, ThroughID: lastID, TurnLimit: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list newest turns: %w", err)
	}
	turns := make([]conversation.StoredTurn, 0, len(rows))
	for _, row := range rows {
		turns = append(turns, conversation.StoredTurn{ID: row.ID, Turn: conversation.Turn{User: row.UserText, Assistant: row.AssistantText}})
	}
	return turns, nil
}

func (s *Store) SaveCompaction(ctx context.Context, key conversation.Key, expected conversation.ContextState, throughID int64, summary string) (bool, error) {
	if strings.TrimSpace(summary) == "" {
		return false, errors.New("nonempty compaction summary required")
	}
	if throughID <= expected.ThroughID || throughID > expected.LastID {
		return false, fmt.Errorf("compaction boundary %d outside snapshot interval (%d, %d]", throughID, expected.ThroughID, expected.LastID)
	}
	n, err := s.q.SaveCompaction(ctx, db.SaveCompactionParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), ThroughID: throughID, Summary: summary,
		ExpectedThroughID: expected.ThroughID, ExpectedSummary: expected.Summary,
	})
	if err != nil {
		return false, fmt.Errorf("save compaction: %w", err)
	}
	return n == 1, nil
}

func (s *Store) ResetContext(ctx context.Context, key conversation.Key) error {
	if err := s.q.ResetContext(ctx, db.ResetContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}); err != nil {
		return fmt.Errorf("reset context: %w", err)
	}
	return nil
}
