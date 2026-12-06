package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

// Before reporting a running job, let the same service gate used by execution
// settle restart state. Missing, out-of-scope and already finished jobs do not
// trigger recovery. Every process starts only after this gate has committed.
func (b bot) bindShellQuery(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) func(context.Context, string) (conversation.ShellJob, error) {
	read := b.history.bindShellQuery(ctx, key, scope)
	if read == nil || b.shells == nil {
		return read
	}
	mapping := sqlite.FeishuMapping{Key: key, Scope: scope}
	return func(ctx context.Context, id string) (conversation.ShellJob, error) {
		job, err := read(ctx, id)
		if err != nil || job.State != conversation.ShellRunning {
			return job, err
		}
		if err := b.shells.recovery.admit(ctx, mapping, nil); err != nil {
			if !b.history.authorizeShellScope(ctx, scope) {
				return conversation.ShellJob{}, conversation.ErrShellJobNotFound
			}
			return conversation.ShellJob{}, err
		}
		// Recheck access and generation in the read that exposes the result.
		return read(ctx, id)
	}
}

// bindShellQuery captures the original mapping and generation before the model runs.
func (h *History) bindShellQuery(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) func(context.Context, string) (conversation.ShellJob, error) {
	if !h.authorizeShellScope(ctx, scope) {
		return nil
	}
	mapped, err := h.writer.LoadFeishuScope(ctx, key)
	if err != nil || mapped != scope {
		return nil
	}
	generation, err := h.writer.ShellGeneration(ctx, key)
	if err != nil || ctx.Err() != nil || !h.authorizeShellScope(ctx, scope) {
		return nil
	}
	jobScope := conversation.ShellJobScope{Key: key, Generation: generation}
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
