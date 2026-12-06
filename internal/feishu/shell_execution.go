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
	if s == nil || ctx.Err() != nil || !s.history.authorizeShellScope(ctx, scope) {
		return ctx
	}
	mapping := sqlite.FeishuMapping{Key: key, Scope: scope}
	if !mapping.Valid() {
		return ctx
	}
	current, err := s.history.writer.LoadFeishuScope(ctx, key)
	if err != nil || current != scope {
		return ctx
	}
	generation, err := s.history.writer.ShellGeneration(ctx, key)
	if err != nil {
		return ctx
	}
	return s.executor.WithFeishuExecution(ctx, conversation.ShellJobScope{Key: key, Generation: generation}, func() bool {
		return s.history.authorizeShellScope(ctx, scope)
	}, canBackground, func(ctx context.Context) error {
		// Recovery is shared with queries and commits before any process starts.
		// Later admissions cannot interrupt a job from this process as stale.
		return s.recovery.admit(ctx, mapping, nil)
	})
}
