package feishu

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

// prepareShellQuery captures the scope before any work on the message. The
// binder later uses the model's context for progress and cancellation.
func (b bot) prepareShellQuery(ctx context.Context, key conversation.Key, scope feishuScope) func(context.Context) context.Context {
	generation, err := b.scoped.History.ShellGeneration(ctx, key)
	if err != nil {
		b.logger.Warn("Feishu shell query unavailable", zap.Error(err))
		return func(modelCtx context.Context) context.Context { return modelCtx }
	}
	jobScope := conversation.ShellJobScope{Key: key, Generation: generation}
	read := func(ctx context.Context, id string) (conversation.ShellJob, error) {
		return b.scoped.History.ReadShellJob(ctx, jobScope, id)
	}
	return func(modelCtx context.Context) context.Context {
		if b.scopedShells == nil {
			return tools.WithFeishuShellQuery(modelCtx, read)
		}
		return b.scopedShells.WithFeishuLiveShellQuery(modelCtx, jobScope, func(ctx context.Context) bool {
			return b.matchesAuthorizedScope(ctx, key, scope)
		}, read)
	}
}
