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
	return func(modelCtx context.Context) context.Context {
		return b.bindShellQuery(modelCtx, jobScope, scope)
	}
}

// bindShellQuery keeps queries in the mapping and generation captured for this turn.
func (b bot) bindShellQuery(ctx context.Context, jobScope conversation.ShellJobScope, scope feishuScope) context.Context {
	authorized := func(ctx context.Context) bool {
		return b.matchesAuthorizedScope(ctx, jobScope.Key, scope)
	}
	if !authorized(ctx) {
		return ctx
	}
	read := func(ctx context.Context, id string) (conversation.ShellJob, error) {
		if !authorized(ctx) {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		job, err := b.scoped.History.ReadShellJob(ctx, jobScope, id)
		if !authorized(ctx) {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		return job, err
	}
	if b.scopedShells == nil {
		return tools.WithFeishuShellQuery(ctx, read)
	}
	return b.scopedShells.WithFeishuLiveShellQuery(ctx, jobScope, authorized, read)
}
