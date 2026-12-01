package telegram

import (
	"context"
	"crypto/rand"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

type shellCompletionTopicKey struct{}

type topicShellCompletions struct {
	store conversation.ShellCompletionStore
	key   conversation.Key
	wake  chan struct{}
}

type shellCompletionNotice struct {
	scope conversation.ShellJobScope
	event conversation.ShellCompletion
}

func withTopicShellCompletions(ctx context.Context, store conversation.ShellCompletionStore, key conversation.Key) context.Context {
	c := &topicShellCompletions{store: store, key: key, wake: make(chan struct{}, 1)}
	c.signal()
	return context.WithValue(ctx, shellCompletionTopicKey{}, c)
}

func shellCompletionsIn(ctx context.Context) *topicShellCompletions {
	c, _ := ctx.Value(shellCompletionTopicKey{}).(*topicShellCompletions)
	return c
}

func (c *topicShellCompletions) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *topicShellCompletions) take(ctx context.Context, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	events, err := c.store.TakeShellCompletions(ctx, scope, limit)
	if len(events) == limit {
		c.signal()
	}
	return events, err
}

func (c *topicShellCompletions) takeNext(ctx context.Context, logger *zap.Logger) *shellCompletionNotice {
	generation, err := c.store.ShellGeneration(ctx, c.key)
	scope := conversation.ShellJobScope{Key: c.key, Generation: generation}
	if err == nil {
		events, claimErr := c.take(ctx, scope, 1)
		if len(events) != 0 {
			return &shellCompletionNotice{scope: scope, event: events[0]}
		}
		err = claimErr
	}
	if err != nil && ctx.Err() == nil {
		logger.Warn("Shell completion claim failed", zap.Error(err))
	}
	return nil
}

func (c *topicShellCompletions) withSource(ctx context.Context, queue *topicInbox, scope conversation.ShellJobScope, claimed func()) context.Context {
	if c == nil {
		return ctx
	}
	return conversation.WithShellCompletionSource(ctx, func(limit int) ([]conversation.ShellCompletion, error) {
		if queue.nextIsReset() {
			return nil, nil
		}
		events, err := c.take(ctx, scope, limit)
		if len(events) != 0 && claimed != nil {
			claimed()
		}
		return events, err
	})
}

func serveShellCompletion(ctx context.Context, b *bot.Bot, session *conversation.Session, queue *topicInbox, notice *shellCompletionNotice, logger *zap.Logger) {
	turnID := rand.Text()
	logger = logger.With(zap.String("turn_id", turnID))
	ctx, turn := tracing.StartTurn(ctx, "telegram.shell_completion", turnID)
	var err error
	defer func() { turn.End(err) }()

	modelCtx, cancel := context.WithCancel(ctx)
	silent := false
	modelCtx = tools.WithShellCompletion(modelCtx, func() { silent = true })
	if shells := backgroundShellsIn(ctx); shells != nil {
		modelCtx = shells.WithTools(modelCtx, notice.scope, nil)
	}
	modelCtx = shellCompletionsIn(ctx).withSource(modelCtx, queue, notice.scope, nil)
	var reply finalReply
	modelCtx = conversation.WithFinalReplyFilter(modelCtx, func(text string) string {
		return reply.prepareAttachments(text, nil)
	})
	reply.text, err = session.ReplyToShellCompletion(modelCtx, notice.event)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			reason, _ := turnErrorDetails(err)
			logger.Warn("Shell completion turn failed", turnErrorFields(err, reason)...)
		}
		return
	}
	if !silent {
		deliverTurn(ctx, b, notice.scope.Key, "answer", reply, nil, logger)
	}
}

func quoteEventInput(text string) (string, bool) {
	text, ticker := conversation.QuoteTickerInput(text)
	text, shell := conversation.QuoteShellCompletionInput(text)
	return text, ticker || shell
}
