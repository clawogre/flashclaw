package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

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
