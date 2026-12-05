package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// EnableEpochs is called before serving. Incomplete rows from a previous
// process will not be edited again and can now be published as unfinished.
func (s *Store) EnableEpochs(ctx context.Context, notify func(int64)) error {
	ids, err := s.q.RecoverEpochTurns(ctx)
	if err != nil {
		return fmt.Errorf("recover epoch turns: %w", err)
	}
	s.notifyEpoch = notify
	for _, id := range ids {
		notify(id)
	}
	return nil
}

func (s *Store) DisableEpochs(ctx context.Context) error {
	return s.q.SealAllActiveEpochs(ctx)
}

// EnableFeishuEpochs is called on the shared writer before starting the transports,
// after all workspace worker startup steps that can fail have completed.
func (s *Store) EnableFeishuEpochs() { s.collectFeishuEpochs = true }

func (s *Store) tracksEpochs(key conversation.Key) bool {
	if isFeishuConversationKey(key) {
		return s.collectFeishuEpochs
	}
	return s.notifyEpoch != nil
}

func advanceEpoch(ctx context.Context, q *db.Queries, key conversation.Key, turn int64) (int64, error) {
	id, err := q.FinalizeEpochTurn(ctx, db.FinalizeEpochTurnParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID), TurnID: turn})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func rotateEpoch(ctx context.Context, q *db.Queries, key conversation.Key, previous, base int64, summary string) (int64, error) {
	e, err := q.ActiveEpoch(ctx, db.ActiveEpochParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err == nil {
		if _, err := advanceEpoch(ctx, q, key, previous); err != nil {
			return 0, err
		}
		if err := q.SealEpoch(ctx, e.ID); err != nil {
			return 0, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	_, err = q.CreateEpoch(ctx, db.CreateEpochParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID),
		BaseThroughID: base, OwnedAfterID: previous, Summary: summary})
	return e.ID, err
}

func (s *Store) publishEpoch(key conversation.Key, id int64) {
	if id != 0 && s.notifyEpoch != nil && !isFeishuConversationKey(key) {
		s.notifyEpoch(id)
	}
}

// FinalizeUnfinishedEpochTurn publishes the stable end of a turn without an assistant reply.
func (s *Store) FinalizeUnfinishedEpochTurn(ctx context.Context, key conversation.Key, turn int64) error {
	if !s.tracksEpochs(key) {
		return nil
	}
	id, err := advanceEpoch(ctx, s.q, key, turn)
	if err != nil {
		return fmt.Errorf("finalize unfinished epoch turn: %w", err)
	}
	s.publishEpoch(key, id)
	return nil
}

func (s *Store) AdvanceEpochMemory(ctx context.Context, id, version int64) error {
	if _, err := s.Epoch(ctx, id); err != nil {
		return err
	}
	n, err := s.q.AdvanceEpochMemory(ctx, db.AdvanceEpochMemoryParams{ID: id, Version: version})
	if err != nil {
		return fmt.Errorf("advance epoch memory: %w", err)
	}
	if n != 1 {
		return errors.New("invalid epoch memory version")
	}
	return nil
}

// OpenEpochReader uses a separate read-only connection to avoid queueing
// snapshot reads on the chat writer's connection.
func OpenEpochReader(ctx context.Context, path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	ds := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_pragma=busy_timeout%281000%29"}
	conn, err := sql.Open("sqlite", ds.String())
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Store{conn: conn, q: db.New(conn)}, nil
}

func (s *Store) Epoch(ctx context.Context, id int64) (conversation.Epoch, error) {
	e, err := s.memoryEpoch(ctx, id)
	if err == nil && isFeishuConversationKey(e.Key) {
		return conversation.Epoch{}, sql.ErrNoRows
	}
	return e, err
}

func (s *Store) memoryEpoch(ctx context.Context, id int64) (conversation.Epoch, error) {
	e, err := s.q.MemoryEpoch(ctx, id)
	return conversation.Epoch{ID: e.ID, Key: conversation.Key{ChatID: e.ChatID, ThreadID: int(e.ThreadID)},
		Summary: e.Summary, BaseThroughID: e.BaseThroughID, OwnedAfterID: e.OwnedAfterID,
		CurrentVersion: e.CurrentVersion, MemoryVersion: e.MemoryVersion}, err
}

func (s *Store) EpochTurns(ctx context.Context, e conversation.Epoch, afterID int64, limit int) ([]conversation.StoredTurn, error) {
	if isFeishuConversationKey(e.Key) {
		return nil, sql.ErrNoRows
	}
	return s.epochTurns(ctx, e, afterID, limit, false)
}

func (s *Store) epochTurns(ctx context.Context, e conversation.Epoch, afterID int64, limit int, textOnly bool) ([]conversation.StoredTurn, error) {
	rows, err := s.q.ListMemoryEpochTurns(ctx, db.ListMemoryEpochTurnsParams{ChatID: e.Key.ChatID, ThreadID: int64(e.Key.ThreadID),
		AfterID: max(afterID, e.BaseThroughID), ThroughID: e.CurrentVersion, TurnLimit: int64(limit)})
	if err != nil {
		return nil, err
	}
	turns := make([]conversation.StoredTurn, 0, len(rows))
	for _, row := range rows {
		ids, err := decodeTurnImageIDs(row.ImageIds)
		if err != nil {
			return nil, err
		}
		turn := conversation.StoredTurn{
			ID:                row.ID,
			ImageIDs:          ids,
			User:              row.UserText,
			Assistant:         row.AssistantText,
			MemoryReplyTarget: row.ReplyTarget,
		}
		if textOnly {
			projectFeishuMemoryTurn(&turn)
		}
		turns = append(turns, turn)
	}
	if textOnly {
		return turns, nil
	}
	if err := attachToolRounds(ctx, s.q, e.Key, turns); err != nil {
		return nil, err
	}
	return turns, nil
}

func (s *Store) beginEpochTurn(ctx context.Context, key conversation.Key, params db.BeginTurnParams, target string) (int64, error) {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin epoch turn transaction: %w", err)
	}
	defer tx.Rollback()
	id, err := insertEpochTurn(ctx, s.q.WithTx(tx), key, params, target)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit epoch turn: %w", err)
	}
	return id, nil
}

func insertEpochTurn(ctx context.Context, q *db.Queries, key conversation.Key, params db.BeginTurnParams, target string) (int64, error) {
	active, err := q.ActiveEpoch(ctx, db.ActiveEpochParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read active epoch: %w", err)
	}
	if err == nil && isFeishuConversationKey(key) {
		// The Feishu lane serializes turns. Before this insert, any unpublished
		// tracked input belongs to a previous, no-longer-writable turn.
		if _, err := q.RecoverScopedFeishuEpochTurns(ctx, int64(key.ThreadID)); err != nil {
			return 0, fmt.Errorf("recover previous Feishu turn: %w", err)
		}
		paused, err := q.HasExcludedMemoryAfter(ctx, db.HasExcludedMemoryAfterParams{
			ThreadID: int64(key.ThreadID), AfterID: active.CurrentVersion,
		})
		if err != nil {
			return 0, fmt.Errorf("check Feishu history-only interval: %w", err)
		}
		if paused {
			if err := q.SealEpoch(ctx, active.ID); err != nil {
				return 0, fmt.Errorf("seal Feishu epoch before resuming collection: %w", err)
			}
			active.ID = 0
		}
	}
	if active.ID == 0 {
		state, err := q.LoadContext(ctx, db.LoadContextParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
		if err != nil {
			return 0, fmt.Errorf("load epoch boundary: %w", err)
		}
		if _, err := q.CreateEpoch(ctx, db.CreateEpochParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID),
			BaseThroughID: state.ThroughID, OwnedAfterID: state.LastID, Summary: state.Summary}); err != nil {
			return 0, fmt.Errorf("create initial epoch: %w", err)
		}
	}
	id, err := q.BeginTurn(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("insert epoch turn: %w", err)
	}
	if target != "" {
		if err := q.SaveMemoryReplyTarget(ctx, db.SaveMemoryReplyTargetParams{TurnID: id, Body: target}); err != nil {
			return 0, fmt.Errorf("save memory reply target: %w", err)
		}
	}
	return id, nil
}

func (s *Store) finishEpochTurn(ctx context.Context, key conversation.Key, params db.FinishTurnParams) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin finish epoch turn: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	n, err := q.FinishTurn(ctx, params)
	if err != nil {
		return fmt.Errorf("save epoch reply: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("finish epoch turn: expected 1 affected row, got %d", n)
	}
	id, err := advanceEpoch(ctx, q, key, params.ID)
	if err != nil {
		return fmt.Errorf("advance epoch version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit epoch reply: %w", err)
	}
	s.publishEpoch(key, id)
	return nil
}

func (s *Store) compactEpoch(ctx context.Context, key conversation.Key, upperID int64, params db.SaveCompactionParams) (bool, error) {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin epoch compaction: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	n, err := q.SaveCompaction(ctx, params)
	if err != nil {
		return false, fmt.Errorf("save epoch compaction: %w", err)
	}
	if n != 1 {
		return false, nil
	}
	// Automatic compaction bounds history by the current turn's ID minus one.
	// IDs are shared by all topics, so resolve that bound to this topic's
	// last included turn before using it as the old epoch's watermark.
	lastID, err := q.LastTurnAtOrBefore(ctx, db.LastTurnAtOrBeforeParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), ThroughID: upperID,
	})
	if err != nil {
		return false, fmt.Errorf("resolve epoch compaction boundary: %w", err)
	}
	id, err := rotateEpoch(ctx, q, key, lastID, params.ThroughID, params.Summary)
	if err != nil {
		return false, fmt.Errorf("rotate compacted epoch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit epoch compaction: %w", err)
	}
	s.publishEpoch(key, id)
	return true, nil
}
