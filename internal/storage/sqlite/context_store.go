package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

var _ conversation.ContextStore = (*Store)(nil)

func (s *Store) BeginTurn(ctx context.Context, key conversation.Key, input string) (int64, error) {
	return s.BeginTurnWithReplyTarget(ctx, key, input, "")
}

// BeginTurnWithReplyTarget persists just the verified question reference for memory extraction.
func (s *Store) BeginTurnWithReplyTarget(ctx context.Context, key conversation.Key, input, target string) (int64, error) {
	return s.beginTurn(ctx, key, input, target, 0)
}

// BeginImageTurn marks the initial reference as an attachment in the same
// transaction as the turn; untrusted input can still contain literal URLs.
func (s *Store) BeginImageTurn(ctx context.Context, key conversation.Key, input, target string) (int64, error) {
	if !vision.IsID(conversation.InitialImageID(input)) {
		return 0, vision.ErrInvalidID
	}
	return s.beginTurn(ctx, key, input, target, 1)
}

func (s *Store) beginTurn(ctx context.Context, key conversation.Key, input, target string, hasImage int64) (int64, error) {
	if strings.TrimSpace(input) == "" {
		return 0, errors.New("nonempty turn input required")
	}
	params := db.BeginTurnParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), UserText: input, HasInitialImage: hasImage}
	if s.notifyEpoch != nil {
		return s.beginEpochTurn(ctx, key, params, target)
	}
	id, err := s.q.BeginTurn(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("begin turn: %w", err)
	}
	return id, nil
}

func (s *Store) AddTurnInputs(ctx context.Context, key conversation.Key, id int64, batch string) error {
	if strings.TrimSpace(batch) == "" {
		return errors.New("nonempty turn input batch required")
	}
	n, err := s.q.AddTurnInputs(ctx, db.AddTurnInputsParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), ID: id, Inputs: batch,
	})
	if err != nil {
		return fmt.Errorf("add turn inputs: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("add turn inputs: expected 1 affected row, got %d", n)
	}
	return nil
}

func (s *Store) FinishTurn(ctx context.Context, key conversation.Key, id int64, answer string) error {
	if strings.TrimSpace(answer) == "" {
		return errors.New("nonempty turn answer required")
	}
	params := db.FinishTurnParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), ID: id, AssistantText: answer}
	if s.notifyEpoch != nil {
		return s.finishEpochTurn(ctx, key, params)
	}
	n, err := s.q.FinishTurn(ctx, params)
	if err != nil {
		return fmt.Errorf("finish turn: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("finish turn: expected 1 affected row, got %d", n)
	}
	return nil
}

func (s *Store) LoadContext(ctx context.Context, key conversation.Key) (conversation.ContextState, error) {
	row, err := s.q.LoadContext(ctx, db.LoadContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err != nil {
		return conversation.ContextState{}, fmt.Errorf("load context: %w", err)
	}
	return conversation.ContextState{ThroughID: row.ThroughID, Summary: row.Summary, LastID: row.LastID}, nil
}

func (s *Store) OldestTurns(ctx context.Context, key conversation.Key, afterID, lastID int64, limit int) ([]conversation.StoredTurn, error) {
	return s.readTurns(ctx, key, limit, func(q *db.Queries) ([]conversation.StoredTurn, error) {
		rows, err := q.ListOldestTurns(ctx, db.ListOldestTurnsParams{
			ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AfterID: afterID, ThroughID: lastID, TurnLimit: int64(limit),
		})
		if err != nil {
			return nil, fmt.Errorf("list oldest turns: %w", err)
		}
		turns := make([]conversation.StoredTurn, 0, len(rows))
		for _, row := range rows {
			turns = append(turns, conversation.StoredTurn{ID: row.ID, HasInitialImage: row.HasInitialImage != 0, Turn: conversation.Turn{User: row.UserText, Assistant: row.AssistantText}})
		}
		return turns, nil
	})
}

func (s *Store) NewestTurns(ctx context.Context, key conversation.Key, afterID, lastID int64, limit int) ([]conversation.StoredTurn, error) {
	return s.readTurns(ctx, key, limit, func(q *db.Queries) ([]conversation.StoredTurn, error) {
		rows, err := q.ListNewestTurns(ctx, db.ListNewestTurnsParams{
			ChatID: key.ChatID, ThreadID: int64(key.ThreadID), AfterID: afterID, ThroughID: lastID, TurnLimit: int64(limit),
		})
		if err != nil {
			return nil, fmt.Errorf("list newest turns: %w", err)
		}
		turns := make([]conversation.StoredTurn, 0, len(rows))
		for _, row := range rows {
			turns = append(turns, conversation.StoredTurn{ID: row.ID, HasInitialImage: row.HasInitialImage != 0, Turn: conversation.Turn{User: row.UserText, Assistant: row.AssistantText}})
		}
		return turns, nil
	})
}

func (s *Store) readTurns(ctx context.Context, key conversation.Key, limit int, read func(*db.Queries) ([]conversation.StoredTurn, error)) ([]conversation.StoredTurn, error) {
	if limit <= 0 {
		return nil, errors.New("positive history limit required")
	}
	// The tool round input boundaries refer to the version of user_text read
	// with them. Read both queries from the same SQLite snapshot.
	tx, err := s.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin history read: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	turns, err := read(q)
	if err != nil {
		return nil, err
	}
	if err := attachToolRounds(ctx, q, key, turns); err != nil {
		return nil, err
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
	params := db.SaveCompactionParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), ThroughID: throughID, Summary: summary,
		ExpectedThroughID: expected.ThroughID, ExpectedSummary: expected.Summary}
	if s.notifyEpoch != nil {
		return s.compactEpoch(ctx, key, expected.LastID, params)
	}
	n, err := s.q.SaveCompaction(ctx, params)
	if err != nil {
		return false, fmt.Errorf("save compaction: %w", err)
	}
	return n == 1, nil
}

func (s *Store) ResetContext(ctx context.Context, key conversation.Key) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin context reset: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	if err := q.ResetContext(ctx, db.ResetContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}); err != nil {
		return fmt.Errorf("reset context: %w", err)
	}
	if err := q.ClearTickers(ctx, db.ClearTickersParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}); err != nil {
		return fmt.Errorf("clear session timers: %w", err)
	}
	if err := q.ClearTickerEvents(ctx, db.ClearTickerEventsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}); err != nil {
		return fmt.Errorf("clear session timer events: %w", err)
	}
	if err := q.ClearShellCompletions(ctx, db.ClearShellCompletionsParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}); err != nil {
		return fmt.Errorf("clear session shell completions: %w", err)
	}
	var epochID int64
	if s.notifyEpoch != nil {
		state, err := q.LoadContext(ctx, db.LoadContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
		if err != nil {
			return fmt.Errorf("load reset boundary: %w", err)
		}
		epochID, err = rotateEpoch(ctx, q, key, state.LastID, state.ThroughID, "")
		if err != nil {
			return fmt.Errorf("renew epoch: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit context reset: %w", err)
	}
	s.publishEpoch(epochID)
	return nil
}
