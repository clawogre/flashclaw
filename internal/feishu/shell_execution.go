package feishu

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

// The executor and restart gate share the lifetime of one Feishu service,
// never a message worker or the Telegram service.
type shellExecution struct {
	history  *History
	executor *tools.BackgroundShells
	recovery *shellRecoveryGate
}

func newShellExecution(ctx context.Context, history *History, workspace string, logger *zap.Logger) *shellExecution {
	return &shellExecution{
		history:  history,
		executor: tools.NewFeishuBackgroundShells(ctx, history.writer, workspace, logger),
		recovery: newShellRecoveryGate(history.writer, history.authorizeShellScope),
	}
}

func (s *shellExecution) bind(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope, canBackground func() bool) context.Context {
	if s == nil {
		return ctx
	}
	jobScope, ok := s.history.shellJobScope(ctx, key, scope)
	if !ok {
		return ctx
	}
	mapping := sqlite.FeishuMapping{Key: key, Scope: scope}
	return s.executor.WithFeishuExecution(ctx, jobScope, func() bool {
		return s.history.authorizeShellScope(ctx, scope)
	}, canBackground, func(ctx context.Context) error {
		// Recovery is shared with queries and commits before any process starts.
		// Later admissions cannot interrupt a job from this process as stale.
		return s.recovery.admit(ctx, mapping, nil)
	})
}

func (b bot) bindScopedShellExecution(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope, canBackground func() bool) context.Context {
	if b.scopedShells == nil {
		return ctx
	}
	generation, err := b.scoped.History.ShellGeneration(ctx, key)
	if err != nil {
		b.logger.Warn("Feishu shell execution unavailable", zap.Error(err))
		return ctx
	}
	jobScope := conversation.ShellJobScope{Key: key, Generation: generation}
	return b.scopedShells.WithFeishuExecution(ctx, jobScope, func() bool {
		return b.authorizes(scope)
	}, canBackground, func(ctx context.Context) error {
		// The lane recovered the scope before assembling any tools.
		return b.scoped.Authorize(ctx, feishuIdentity(scope), key)
	})
}
