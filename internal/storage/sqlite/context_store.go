package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite/db"
	"flashclaw/internal/vision"
)

var _ conversation.ContextStore = (*Store)(nil)

func (s *Store) BeginTurn(ctx context.Context, key conversation.Key, input string) (int64, error) {
	return s.BeginTurnWithReplyTarget(ctx, key, input, "")
}

// BeginTurnWithReplyTarget persists just the verified question reference for memory extraction.
func (s *Store) BeginTurnWithReplyTarget(ctx context.Context, key conversation.Key, input, target string) (int64, error) {
	return s.beginTurn(ctx, key, input, target, nil, "")
}

// BeginImageTurn saves ordered image references alongside the untouched input.
func (s *Store) BeginImageTurn(ctx context.Context, key conversation.Key, input, target string, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, vision.ErrInvalidID
	}
	return s.beginTurn(ctx, key, input, target, ids, "")
}

func (s *Store) BeginGroupImageTurn(ctx context.Context, key conversation.Key, input, target string, ids []string, groupID string) (int64, error) {
	if len(ids) == 0 || groupID == "" || len(groupID) > 128 {
		return 0, errors.New("invalid image group")
	}
	return s.beginTurn(ctx, key, input, target, ids, groupID)
}

func (s *Store) beginTurn(ctx context.Context, key conversation.Key, input, target string, ids []string, groupID string) (int64, error) {
	if strings.TrimSpace(input) == "" && len(ids) == 0 {
		return 0, errors.New("nonempty turn input required")
	}
	imageIDs := "[]"
	if len(ids) != 0 {
		if err := conversation.ValidateImageIDs(ids); err != nil {
			return 0, err
		}
		body, err := json.Marshal(ids)
		if err != nil {
			return 0, fmt.Errorf("encode turn image IDs: %w", err)
		}
		imageIDs = string(body)
	}
	params := db.BeginTurnParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), UserText: input, ImageIds: imageIDs, ImageGroupID: groupID}
	if s.tracksEpochs(key) {
		return s.beginEpochTurn(ctx, key, params, target)
	}
	return insertUntrackedTurn(ctx, s.q, params, s.excludeUntrackedMemory || isFeishuConversationKey(key))
}

func insertUntrackedTurn(ctx context.Context, q *db.Queries, params db.BeginTurnParams, excludeMemory bool) (int64, error) {
	// History written while Feishu collection is off stays outside extraction.
	if excludeMemory {
		params.MemoryExcluded = 1
	}
	id, err := q.BeginTurn(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("begin turn: %w", err)
	}
	return id, nil
}

func decodeTurnImageIDs(raw string) ([]string, error) {
	if raw == "[]" {
		return nil, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil || ids == nil {
		return nil, errors.New("invalid stored turn image list")
	}
	if err := conversation.ValidateImageIDs(ids); err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *Store) AddTurnInputs(ctx context.Context, key conversation.Key, id int64, batch string) error {
	return addTurnInputs(ctx, s.q, key, id, batch)
}

func addTurnInputs(ctx context.Context, q *db.Queries, key conversation.Key, id int64, batch string) error {
	if strings.TrimSpace(batch) == "" {
		return errors.New("nonempty turn input batch required")
	}
	n, err := q.AddTurnInputs(ctx, db.AddTurnInputsParams{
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
	if s.tracksEpochs(key) {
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
			turn, err := decodeStoredTurn(row)
			if err != nil {
				return nil, err
			}
			turns = append(turns, turn)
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
			turn, err := decodeStoredTurn(db.ListOldestTurnsRow(row))
			if err != nil {
				return nil, err
			}
			turns = append(turns, turn)
		}
		return turns, nil
	})
}

func decodeStoredTurn(row db.ListOldestTurnsRow) (conversation.StoredTurn, error) {
	ids, err := decodeTurnImageIDs(row.ImageIds)
	if err != nil {
		return conversation.StoredTurn{}, err
	}
	return conversation.StoredTurn{
		ID:           row.ID,
		ImageIDs:     ids,
		ImageGroupID: row.ImageGroupID,
		User:         row.UserText,
		Assistant:    row.AssistantText,
	}, nil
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
	if s.tracksEpochs(key) {
		return s.compactEpoch(ctx, key, expected.LastID, params)
	}
	n, err := s.q.SaveCompaction(ctx, params)
	if err != nil {
		return false, fmt.Errorf("save compaction: %w", err)
	}
	return n == 1, nil
}

// RoutingSessionID lazily assigns an opaque identifier to the active context.
func (s *Store) RoutingSessionID(ctx context.Context, key conversation.Key) (string, error) {
	threadID := int64(key.ThreadID)
	id, err := s.q.LoadRoutingSessionID(ctx, db.LoadRoutingSessionIDParams{ChatID: key.ChatID, ThreadID: threadID})
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("load routing session ID: %w", err)
	}
	id, err = s.q.InitRoutingSessionID(ctx, db.InitRoutingSessionIDParams{
		ChatID: key.ChatID, ThreadID: threadID, RoutingSessionID: generatedid.New(generatedid.Route),
	})
	if err != nil {
		return "", fmt.Errorf("initialize routing session ID: %w", err)
	}
	return id, nil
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
	if s.tracksEpochs(key) {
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
	s.publishEpoch(key, epochID)
	return nil
}
