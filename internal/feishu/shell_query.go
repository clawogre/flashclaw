package feishu

import (
	"context"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

// shellJobScope pins the verified mapping and its current generation before
// the model runs. Job IDs never select a different mapping or generation.
func (h *History) shellJobScope(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) (conversation.ShellJobScope, bool) {
	mapping := sqlite.FeishuMapping{Key: key, Scope: scope}
	if ctx.Err() != nil || !mapping.Valid() || !h.authorizeShellScope(ctx, scope) {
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
// binder later uses the model's context for progress and cancellation.
func (b bot) prepareShellQuery(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) func(context.Context) context.Context {
	if b.scoped != nil {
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
	if b.shells == nil {
		if read := b.history.bindShellQuery(ctx, key, scope); read != nil {
			return func(modelCtx context.Context) context.Context { return tools.WithFeishuShellQuery(modelCtx, read) }
		}
	} else if jobScope, ok := b.history.shellJobScope(ctx, key, scope); ok {
		mapping := sqlite.FeishuMapping{Key: key, Scope: scope}
		authorized := func(ctx context.Context) bool { return b.history.authorizeShellScope(ctx, scope) }
		return func(modelCtx context.Context) context.Context {
			return b.shells.executor.WithFeishuLiveShellQuery(modelCtx, jobScope, authorized, func(ctx context.Context, id string) (conversation.ShellJob, error) {
				job, err := b.history.readShellJob(ctx, jobScope, scope, id)
				if err != nil || job.State != conversation.ShellRunning {
					return job, err
				}
				// Execution and query share this gate. Recovery only runs once
				// per mapping, before any process in this instance starts.
				if err := b.shells.recovery.admit(ctx, mapping, nil); err != nil {
					return conversation.ShellJob{}, err
				}
				return b.history.readShellJob(ctx, jobScope, scope, id)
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
		return h.readShellJob(ctx, jobScope, scope, id)
	}
}

func (h *History) readShellJob(ctx context.Context, jobScope conversation.ShellJobScope, scope sqlite.FeishuScope, id string) (conversation.ShellJob, error) {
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
