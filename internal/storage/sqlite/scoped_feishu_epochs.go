package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// ScopedFeishuEpochs binds worker operations to one existing mapping. The
// authorizer checks current app, account and chat authorization on each call.
type ScopedFeishuEpochs struct {
	store     *Store
	key       conversation.Key
	scope     FeishuScope
	authorize func(context.Context, FeishuScope) bool
}

func (s *Store) BindFeishuEpochs(ctx context.Context, key conversation.Key, scope FeishuScope, authorize func(context.Context, FeishuScope) bool) (*ScopedFeishuEpochs, error) {
	source := &ScopedFeishuEpochs{store: s, key: key, scope: scope, authorize: authorize}
	if err := source.checkAuthorization(ctx); err != nil {
		return nil, err
	}
	mapped, err := s.LoadFeishuScope(ctx, key)
	if err != nil {
		return nil, err
	}
	if mapped != scope {
		return nil, errors.New("mapped key does not match the Feishu epoch scope")
	}
	return source, nil
}

func (s *ScopedFeishuEpochs) checkAuthorization(ctx context.Context) error {
	if s.authorize == nil || !s.scope.valid() || !s.authorize(ctx, s.scope) {
		return errors.New("unauthorized Feishu epoch scope")
	}
	return nil
}

func (s *ScopedFeishuEpochs) NextPendingEpoch(ctx context.Context, after int64) (int64, error) {
	if err := s.checkAuthorization(ctx); err != nil {
		return 0, err
	}
	return s.store.q.NextScopedFeishuEpoch(ctx, db.NextScopedFeishuEpochParams{AfterEpoch: after, ThreadID: int64(s.key.ThreadID)})
}

// RecoverInterruptedTurns requires the caller's per-scope admission guard.
// withIdle must call recover synchronously only while all turn writers for this
// scope are excluded, or skip it when any turn is live. Startup can use this
// before admitting traffic, with exclusive ownership of the database writer.
func (s *ScopedFeishuEpochs) RecoverInterruptedTurns(ctx context.Context, withIdle func(recover func() error) error) error {
	if withIdle == nil {
		return errors.New("exclusive turn admission is required for Feishu epoch recovery")
	}
	return withIdle(func() error {
		if err := s.checkAuthorization(ctx); err != nil {
			return err
		}
		_, err := s.store.q.RecoverScopedFeishuEpochTurns(ctx, int64(s.key.ThreadID))
		if err != nil {
			return fmt.Errorf("recover scoped Feishu epoch turns: %w", err)
		}
		return nil
	})
}

func (s *ScopedFeishuEpochs) load(ctx context.Context, id int64) (conversation.Epoch, error) {
	if err := s.checkAuthorization(ctx); err != nil {
		return conversation.Epoch{}, err
	}
	e, err := s.store.memoryEpoch(ctx, id)
	if err == nil && e.Key != s.key {
		return conversation.Epoch{}, sql.ErrNoRows
	}
	return e, err
}

func (s *ScopedFeishuEpochs) Epoch(ctx context.Context, id int64) (conversation.Epoch, error) {
	e, err := s.load(ctx, id)
	if err != nil {
		return e, err
	}
	return s.store.feishuMemorySummary(ctx, e)
}

func (s *ScopedFeishuEpochs) EpochTurns(ctx context.Context, snapshot conversation.Epoch, afterID int64, limit int) ([]conversation.StoredTurn, error) {
	e, err := s.load(ctx, snapshot.ID)
	if err != nil {
		return nil, err
	}
	if snapshot.Key != e.Key || snapshot.BaseThroughID != e.BaseThroughID || snapshot.OwnedAfterID != e.OwnedAfterID ||
		snapshot.CurrentVersion < e.OwnedAfterID || snapshot.CurrentVersion > e.CurrentVersion {
		return nil, errors.New("invalid scoped Feishu epoch snapshot")
	}
	e.CurrentVersion = snapshot.CurrentVersion
	return s.store.epochTurns(ctx, e, afterID, limit, true)
}

func (s *ScopedFeishuEpochs) DailyCommit(ctx context.Context, id int64) (string, error) {
	if _, err := s.load(ctx, id); err != nil {
		return "", err
	}
	return s.store.feishuDailyCommit(ctx, id)
}

func (s *ScopedFeishuEpochs) RecordDailyCommit(ctx context.Context, id int64, day string) error {
	if _, err := s.load(ctx, id); err != nil {
		return err
	}
	return s.store.recordFeishuDailyCommit(ctx, id, day)
}

func (s *ScopedFeishuEpochs) Advance(ctx context.Context, id, version int64) error {
	if _, err := s.load(ctx, id); err != nil {
		return err
	}
	return s.store.advanceFeishuEpochMemory(ctx, id, version)
}

// MemoryPosition returns the stable source identity and persisted scheduling cursor.
func (s *ScopedFeishuEpochs) MemoryPosition(ctx context.Context) (identity string, after int64, err error) {
	if err = s.checkAuthorization(ctx); err != nil {
		return "", 0, err
	}
	return s.store.feishuMemoryPosition(ctx, s.key)
}

func (s *ScopedFeishuEpochs) SetPendingCursor(ctx context.Context, id int64) error {
	if _, err := s.load(ctx, id); err != nil {
		return err
	}
	return s.store.q.SetFeishuMappingCursor(ctx, db.SetFeishuMappingCursorParams{EpochID: id, ScopeID: -int64(s.key.ThreadID)})
}
