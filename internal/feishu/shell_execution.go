package feishu

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

func (b bot) bindScopedShellExecution(ctx context.Context, key conversation.Key, scope feishuScope, canBackground func() bool) context.Context {
	if b.scopedShells == nil || !b.matchesAuthorizedScope(ctx, key, scope) {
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
