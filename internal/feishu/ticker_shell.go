package feishu

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

// bindTickerShell prepares the catalog before the first dispatch, but does not
// execute or query until the timer turn is durably claimed in this mapping.
func (b bot) bindTickerShell(ctx context.Context, key conversation.Key, scope feishuScope, claimed func() int64) context.Context {
	generation, err := b.scoped.History.ShellGeneration(ctx, key)
	if err != nil {
		b.logger.Warn("Feishu timer shell tools unavailable", zap.Error(err))
		return ctx
	}
	jobScope := conversation.ShellJobScope{Key: key, Generation: generation}
	verify := func(ctx context.Context) error {
		if claimed() == 0 {
			return errors.New("timer turn has not been claimed")
		}
		current, err := b.scoped.History.ShellGeneration(ctx, key)
		if err != nil {
			return err
		}
		if current != generation {
			return errors.New("timer shell session has changed")
		}
		return nil
	}
	read := func(ctx context.Context, id string) (conversation.ShellJob, error) {
		if verify(ctx) != nil {
			return conversation.ShellJob{}, conversation.ErrShellJobNotFound
		}
		return b.scoped.History.ReadShellJob(ctx, jobScope, id)
	}
	if b.scopedShells == nil {
		return tools.WithFeishuShellQuery(ctx, read)
	}
	ctx = b.scopedShells.WithFeishuLiveShellQuery(ctx, jobScope, func(ctx context.Context) bool {
		// The read callback checks the claim, including before waiting on a job.
		return b.matchesAuthorizedScope(ctx, key, scope)
	}, read)
	return b.scopedShells.WithFeishuExecution(ctx, jobScope, func() bool {
		return b.authorizes(scope)
	}, verify)
}
