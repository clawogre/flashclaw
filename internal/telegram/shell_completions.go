package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/tools"
)

const (
	shellClaimRetryInitial = time.Second
	shellClaimRetryMax     = 30 * time.Second
)

type shellCompletionTopicKey struct{}

type topicShellCompletions struct {
	store interface {
		ShellGeneration(context.Context, conversation.Key) (int64, error)
	}
	key  conversation.Key
	wake chan struct{}

	// Only the topic worker owns the retry state. Producers only signal wake.
	retryAt time.Time
	backoff time.Duration
}

type shellCompletionNotice struct {
	scope  conversation.ShellJobScope
	event  conversation.ShellCompletion
	turnID int64
}

func withTopicShellCompletions(ctx context.Context, store interface {
	ShellGeneration(context.Context, conversation.Key) (int64, error)
}, key conversation.Key) context.Context {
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	events, err := c.store.(conversation.ShellCompletionStore).TakeShellCompletions(ctx, scope, limit)
	if len(events) == limit {
		c.signal()
	}
	return events, err
}

func (c *topicShellCompletions) takeNext(ctx context.Context, logger *zap.Logger) *shellCompletionNotice {
	notice, err := c.claimNext(ctx)
	if err == nil {
		c.retryAt, c.backoff = time.Time{}, 0
	} else if ctx.Err() == nil {
		logger.Warn("Shell completion claim failed", zap.Error(err))
		c.backoff = min(shellClaimRetryMax, max(shellClaimRetryInitial, c.backoff*2))
		c.retryAt = time.Now().Add(c.backoff)
	}
	return notice
}

func (c *topicShellCompletions) claimNext(ctx context.Context) (*shellCompletionNotice, error) {
	// Resolve the current generation on every attempt, including retries.
	generation, err := c.store.ShellGeneration(ctx, c.key)
	if err != nil {
		return nil, err
	}
	scope := conversation.ShellJobScope{Key: c.key, Generation: generation}
	if scoped, ok := c.store.(*single.TextHistory); ok {
		id, events, err := scoped.ClaimShellExits(ctx, scope, 0, 1)
		if err != nil || len(events) == 0 {
			return nil, err
		}
		c.signal()
		return &shellCompletionNotice{scope: scope, event: events[0], turnID: id}, nil
	}
	events, err := c.take(ctx, scope, 1)
	if len(events) == 0 {
		return nil, err
	}
	return &shellCompletionNotice{scope: scope, event: events[0]}, nil
}

func (c *topicShellCompletions) withSource(ctx context.Context, queue *topicInbox, scope conversation.ShellJobScope, claimed func([]conversation.ShellCompletion)) context.Context {
	if c == nil {
		return ctx
	}
	if scoped, ok := c.store.(*single.TextHistory); ok {
		return conversation.WithRecordedShellCompletionSource(ctx, func(ctx context.Context, id int64, limit int) ([]conversation.ShellCompletion, error) {
			if queue.nextIsReset() {
				return nil, nil
			}
			_, events, err := scoped.ClaimShellExits(ctx, scope, id, limit)
			if len(events) == limit {
				c.signal()
			}
			if len(events) != 0 && claimed != nil {
				claimed(events)
			}
			return events, err
		})
	}
	return conversation.WithShellCompletionSource(ctx, func(limit int) ([]conversation.ShellCompletion, error) {
		if queue.nextIsReset() {
			return nil, nil
		}
		events, err := c.take(ctx, scope, limit)
		if len(events) != 0 && claimed != nil {
			claimed(events)
		}
		return events, err
	})
}

func reportShellCompletion(report func(progressLine), event conversation.ShellCompletion) {
	if event.State != conversation.ShellExited {
		return
	}
	report(progressLine{text: "🏁 任务结束：「" + conversation.ShellJobDisplayName(event.Name) + "」"})
}

func serveShellCompletion(ctx context.Context, b *bot.Bot, session *conversation.Session, queue *topicInbox, notice *shellCompletionNotice, logger *zap.Logger) {
	turnID := generatedid.New(generatedid.Turn)
	ctx = queue.beginDebugTurn(ctx, 0, turnID)
	defer queue.finishDebugTurn()
	logger = logger.With(zap.String("turn_id", turnID))
	ctx, turn := startTelegramTurn(ctx, b, notice.scope.Key, "telegram.shell_completion", turnID)
	queue.debugTrace(ctx)
	var err error
	savedFinal, completed := false, false
	defer func() {
		if conversation.IsShutdown(ctx) && !completed {
			err = conversation.ErrShutdown
			markTopicInterrupted(ctx)
		}
		turn.End(err)
	}()

	// This turn has no timer source. Keep pending timer notices with the
	// turn that can claim them and give this completion its own progress.
	progress := startProgressSegment(conversation.ShutdownGrace(ctx), b, notice.scope.Key, nil, "", false)
	reportShellCompletion(progress.reportLine, notice.event)
	modelCtx, cancel := context.WithCancel(ctx)
	modelCtx = tools.WithActivitySink(modelCtx, progress.reportActivity)
	var silentReason string
	modelCtx = tools.WithShellCompletion(modelCtx)
	modelCtx = conversation.WithSavedFinalObserver(modelCtx, func() { savedFinal = true })
	modelCtx = tools.WithDoNothing(modelCtx, func(reason string) { silentReason = reason })
	if shells := backgroundShellsIn(ctx); shells != nil {
		modelCtx = shells.WithTools(modelCtx, notice.scope, func() bool { return true })
	}
	completions := shellCompletionsIn(ctx)
	if tickers := tickersIn(ctx); tickers != nil && completions != nil && tickers.key == notice.scope.Key && completions.key == notice.scope.Key {
		modelCtx = tools.WithTickerManager(modelCtx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
			generation, err := completions.store.ShellGeneration(ctx, notice.scope.Key)
			if err != nil || generation != notice.scope.Generation {
				return conversation.TickerResult{}, errors.New("shell session is unavailable or has changed; continue without changing timers")
			}
			return tickers.manage(ctx, cmd)
		})
	}
	modelCtx = completions.withSource(modelCtx, queue, notice.scope, func(events []conversation.ShellCompletion) {
		for _, event := range events {
			reportShellCompletion(progress.reportLine, event)
		}
	})
	var reply finalReply
	modelCtx = conversation.WithFinalReplyFilter(modelCtx, func(text string) string {
		return reply.prepareAttachments(text, nil)
	})
	if notice.turnID != 0 {
		reply.text, err = session.ReplyToClaimedShellCompletion(modelCtx, notice.turnID, notice.event)
	} else {
		reply.text, err = session.ReplyToShellCompletion(modelCtx, notice.event)
	}
	cancel()
	if err == nil && silentReason != "" {
		progress.reportSilentCompletion(silentReason)
	}
	progress.finish().log(logger)
	if err != nil {
		if ctx.Err() == nil {
			reason, _ := turnErrorDetails(err)
			logTurnError(logger, "Shell completion turn failed", err, reason, time.Now())
		}
		return
	}
	if silentReason != "" {
		completed = true
		return
	}
	queue.debugPhase(debugSend)
	if savedFinal {
		completed = deliverTurn(conversation.ShutdownGrace(ctx), b, notice.scope.Key, "answer", reply, nil, turnID, logger)
		return
	}
	completed = deliverTurn(ctx, b, notice.scope.Key, "answer", reply, nil, turnID, logger)
}

func quoteEventInput(text string) (string, bool) {
	text, ticker := conversation.QuoteTickerInput(text)
	text, shell := conversation.QuoteShellCompletionInput(text)
	return text, ticker || shell
}
