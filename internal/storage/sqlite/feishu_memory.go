package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"flashclaw/internal/conversation"

	"flashclaw/internal/storage/sqlite/db"
)

// FeishuMemorySource contains source metadata only. ChatDigest is a filesystem
// locator in the catalog and a scope digest in the source database itself.
type FeishuMemorySource struct {
	ChatDigest string
	Identity   string
	Group      bool
	LastEpoch  int64
}

func feishuMemorySource(row db.FeishuMemorySource) FeishuMemorySource {
	return FeishuMemorySource{row.ChatDigest, row.Identity, row.IsGroup == 1, row.LastEpoch}
}

func (s *Store) FeishuMemorySource(ctx context.Context, digest string) (FeishuMemorySource, error) {
	row, err := s.q.GetFeishuMemorySource(ctx, digest)
	return feishuMemorySource(row), err
}

func (s *Store) RegisterFeishuMemorySource(ctx context.Context, source FeishuMemorySource) (FeishuMemorySource, error) {
	var group int64
	if source.Group {
		group = 1
	}
	err := s.q.RegisterFeishuMemorySource(ctx, db.RegisterFeishuMemorySourceParams{
		ChatDigest: source.ChatDigest, Identity: source.Identity, IsGroup: group,
	})
	if err != nil {
		return FeishuMemorySource{}, err
	}
	return s.FeishuMemorySource(ctx, source.ChatDigest)
}

func (s *Store) FeishuMemorySources(ctx context.Context, after string, limit int64) ([]FeishuMemorySource, error) {
	rows, err := s.q.ListFeishuMemorySources(ctx, db.ListFeishuMemorySourcesParams{AfterDigest: after, PageSize: limit})
	if err != nil {
		return nil, err
	}
	sources := make([]FeishuMemorySource, 0, len(rows))
	for _, row := range rows {
		sources = append(sources, feishuMemorySource(row))
	}
	return sources, nil
}

func (s *Store) SetFeishuMemoryCursor(ctx context.Context, source FeishuMemorySource, epoch int64) error {
	return s.q.SetFeishuMemoryCursor(ctx, db.SetFeishuMemoryCursorParams{
		ChatDigest: source.ChatDigest, Identity: source.Identity, EpochID: epoch,
	})
}

func (s *Store) NextFeishuMemoryEpoch(ctx context.Context, after int64) (int64, error) {
	return s.q.NextFeishuMemoryEpoch(ctx, after)
}

// RecoverMemoryEpochs publishes interrupted turns to a polling consumer.
// The caller must exclude live turns in this source while recovering.
func (s *Store) RecoverMemoryEpochs(ctx context.Context) error {
	_, err := s.q.RecoverEpochTurns(ctx)
	return err
}

// ExcludeUntrackedTurnsFromMemory marks history-only turns at insertion time.
// Enabled epochs still use the ordinary transactional insert and watermark.
func (s *Store) ExcludeUntrackedTurnsFromMemory() { s.excludeUntrackedMemory = true }

// FeishuEpochReader uses the normal epoch reader and withholds any compaction
// summary that could have incorporated a history-only turn.
type FeishuEpochReader struct{ *Store }

func (r FeishuEpochReader) Epoch(ctx context.Context, id int64) (conversation.Epoch, error) {
	e, err := r.Store.Epoch(ctx, id)
	if err != nil {
		return e, err
	}
	return r.feishuMemorySummary(ctx, e)
}

func (s *Store) feishuMemorySummary(ctx context.Context, e conversation.Epoch) (conversation.Epoch, error) {
	if e.Summary == "" {
		return e, nil
	}
	excluded, err := s.q.HasExcludedMemoryThrough(ctx, db.HasExcludedMemoryThroughParams{
		ChatID: e.Key.ChatID, ThreadID: int64(e.Key.ThreadID), ThroughID: e.BaseThroughID,
	})
	if excluded {
		e.Summary = ""
	}
	return e, err
}

// EpochTurns supplies text to shared memory while typed pixels stay in chat history.
func (r FeishuEpochReader) EpochTurns(ctx context.Context, e conversation.Epoch, afterID int64, limit int) ([]conversation.StoredTurn, error) {
	turns, err := r.Store.EpochTurns(ctx, e, afterID, limit)
	for i := range turns {
		projectFeishuMemoryTurn(&turns[i])
	}
	return turns, err
}

func projectFeishuMemoryTurn(turn *conversation.StoredTurn) {
	if len(turn.ImageIDs) != 0 && turn.User == "" {
		turn.User = "User sent an image."
	}
	turn.ImageIDs = nil
}

func (s *Store) FeishuDailyCommit(ctx context.Context, epoch int64) (string, error) {
	e, err := s.memoryEpoch(ctx, epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if isFeishuConversationKey(e.Key) {
		return "", sql.ErrNoRows
	}
	return s.feishuDailyCommit(ctx, epoch)
}

func (s *Store) feishuDailyCommit(ctx context.Context, epoch int64) (string, error) {
	day, err := s.q.GetFeishuDailyCommit(ctx, epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return day, err
}

func (s *Store) RecordFeishuDailyCommit(ctx context.Context, epoch int64, day string) error {
	if _, err := s.Epoch(ctx, epoch); err != nil {
		return err
	}
	return s.recordFeishuDailyCommit(ctx, epoch, day)
}

func (s *Store) recordFeishuDailyCommit(ctx context.Context, epoch int64, day string) error {
	return s.q.RecordFeishuDailyCommit(ctx, db.RecordFeishuDailyCommitParams{EpochID: epoch, Day: day})
}

func (s *Store) AdvanceFeishuEpochMemory(ctx context.Context, epoch, version int64) error {
	if _, err := s.Epoch(ctx, epoch); err != nil {
		return err
	}
	return s.advanceFeishuEpochMemory(ctx, epoch, version)
}

func (s *Store) advanceFeishuEpochMemory(ctx context.Context, epoch, version int64) error {
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin Feishu memory progress: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	n, err := q.AdvanceEpochMemory(ctx, db.AdvanceEpochMemoryParams{ID: epoch, Version: version})
	if err != nil {
		return fmt.Errorf("update Feishu memory progress: %w", err)
	}
	if n != 1 {
		return errors.New("invalid Feishu epoch memory version")
	}
	if err := q.ClearFeishuDailyCommit(ctx, epoch); err != nil {
		return fmt.Errorf("clear Feishu daily commit: %w", err)
	}
	return tx.Commit()
}
