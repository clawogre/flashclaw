package sqlite

import (
	"context"
	"errors"
	"fmt"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// ScopedFeishuShellRecovery binds restart recovery to one existing, append-only mapping.
type ScopedFeishuShellRecovery struct {
	store     *Store
	key       conversation.Key
	scope     FeishuScope
	authorize func(context.Context, FeishuScope) bool
}

// BindFeishuShellRecovery verifies the exact mapping for key. The authorizer
// must check the current app and operator and allow private chats and currently
// allowlisted groups. It must use only in-memory state, since recovery also
// calls it inside a write transaction.
func (s *Store) BindFeishuShellRecovery(ctx context.Context, key conversation.Key, scope FeishuScope, authorize func(context.Context, FeishuScope) bool) (*ScopedFeishuShellRecovery, error) {
	recovery := &ScopedFeishuShellRecovery{store: s, key: key, scope: scope, authorize: authorize}
	if err := recovery.check(ctx); err != nil {
		return nil, err
	}
	mapped, err := s.LoadFeishuScope(ctx, key)
	if err != nil {
		return nil, err
	}
	if mapped != scope {
		return nil, errors.New("mapped key does not match the Feishu shell recovery scope")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return recovery, nil
}

func (s *ScopedFeishuShellRecovery) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.authorize == nil || !s.scope.valid() {
		return errors.New("valid Feishu shell recovery scope and authorizer required")
	}
	allowed := s.authorize(ctx, s.scope)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !allowed {
		return errors.New("unauthorized Feishu shell recovery scope")
	}
	return nil
}

// RecoverShellJobs marks this mapping's running jobs interrupted and reports
// whether its current generation has a queued completion. It preserves the
// queue and returns the result after commit.
func (s *ScopedFeishuShellRecovery) RecoverShellJobs(ctx context.Context) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	tx, err := s.store.conn.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin Feishu shell recovery: %w", err)
	}
	defer tx.Rollback()
	q := s.store.q.WithTx(tx)
	key := db.InterruptShellJobsForKeyParams{ChatID: s.key.ChatID, ThreadID: int64(s.key.ThreadID)}
	if err := q.InterruptShellJobsForKey(ctx, key); err != nil {
		return false, fmt.Errorf("interrupt Feishu shell jobs: %w", err)
	}
	pending, err := s.hasPending(ctx, q)
	if err != nil {
		return false, err
	}
	if err := s.check(ctx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("commit Feishu shell recovery: %w", err)
	}
	return pending, nil
}

// HasPendingShellCompletions checks only this mapping's current generation.
func (s *ScopedFeishuShellRecovery) HasPendingShellCompletions(ctx context.Context) (bool, error) {
	if err := s.check(ctx); err != nil {
		return false, err
	}
	return s.hasPending(ctx, s.store.q)
}

func (s *ScopedFeishuShellRecovery) hasPending(ctx context.Context, q *db.Queries) (bool, error) {
	pending, err := q.HasPendingShellCompletionsForKey(ctx, db.HasPendingShellCompletionsForKeyParams{
		ChatID: s.key.ChatID, ThreadID: int64(s.key.ThreadID),
	})
	if err != nil {
		return false, fmt.Errorf("check pending Feishu shell completions: %w", err)
	}
	return pending, nil
}

// ClaimShellCompletions consumes pending events before any delivery attempt.
func (s *ScopedFeishuShellRecovery) ClaimShellCompletions(ctx context.Context, limit int) ([]conversation.ShellCompletion, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	tx, err := s.store.conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin Feishu shell completion claim: %w", err)
	}
	defer tx.Rollback()
	q := s.store.q.WithTx(tx)
	generation, err := q.ShellGeneration(ctx, db.ShellGenerationParams{ChatID: s.key.ChatID, ThreadID: int64(s.key.ThreadID)})
	if err != nil {
		return nil, fmt.Errorf("load Feishu shell generation: %w", err)
	}
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	events, err := takeShellCompletions(ctx, q, conversation.ShellJobScope{Key: s.key, Generation: generation}, limit)
	if err != nil {
		return nil, err
	}
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit Feishu shell completion claim: %w", err)
	}
	return events, nil
}
