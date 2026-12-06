package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

// shellJobScope pins the verified mapping and its current generation. Job IDs
// never select a different mapping or generation.
func (h *History) shellJobScope(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) (conversation.ShellJobScope, bool) {
	if ctx.Err() != nil || !h.authorizeShellScope(ctx, scope) {
		return conversation.ShellJobScope{}, false
	}
	mapped, err := h.writer.LoadFeishuScope(ctx, key)
	if err != nil || mapped != scope {
		return conversation.ShellJobScope{}, false
	}
	generation, err := h.writer.ShellGeneration(ctx, key)
	if err != nil || ctx.Err() != nil || !h.authorizeShellScope(ctx, scope) {
		return conversation.ShellJobScope{}, false
	}
	return conversation.ShellJobScope{Key: key, Generation: generation}, true
}

// prepareShellQuery captures the scope before any work on the message. The
// returned binder later uses the model's context for progress and cancellation.
func (b bot) prepareShellQuery(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) func(context.Context) context.Context {
	if b.shells == nil {
		if read := b.history.bindShellQuery(ctx, key, scope); read != nil {
			return func(modelCtx context.Context) context.Context { return tools.WithFeishuShellQuery(modelCtx, read) }
		}
	} else if jobScope, ok := b.history.shellJobScope(ctx, key, scope); ok {
		return func(modelCtx context.Context) context.Context {
			return b.shells.executor.WithFeishuLiveShellQuery(modelCtx, jobScope, func() bool {
				return b.history.authorizeShellScope(modelCtx, scope)
			})
		}
	}
	return func(modelCtx context.Context) context.Context { return modelCtx }
}

// bindShellQuery is the persisted-only fallback when the executor is absent.
func (h *History) bindShellQuery(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) func(context.Context, string) (conversation.ShellJob, error) {
	jobScope, ok := h.shellJobScope(ctx, key, scope)
	if !ok {
		return nil
	}
	return func(ctx context.Context, id string) (conversation.ShellJob, error) {
		if !h.authorizeShellScope(ctx, scope) {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		// The mapping is append-only. ReadShellJob checks the captured and
		// current generation in the same statement that reads the output.
		job, err := h.writer.ReadShellJob(ctx, jobScope, id)
		if !h.authorizeShellScope(ctx, scope) {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		return job, err
	}
}
