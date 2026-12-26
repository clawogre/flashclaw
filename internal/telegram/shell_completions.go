package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

const (
	shellClaimRetryInitial = time.Second
	shellClaimRetryMax     = 30 * time.Second
)

type shellCompletionTopicKey struct{}

type shellCompletionStore interface {
	ShellGeneration(context.Context, conversation.Key) (int64, error)
	ClaimShellExits(context.Context, conversation.ShellJobScope, int64, int) (int64, []conversation.ShellCompletion, error)
}

type topicShellCompletions struct {
	store shellCompletionStore
	key   conversation.Key
	wake  chan struct{}

	// Only the topic worker owns the retry state. Producers only signal wake.
	retryAt time.Time
	backoff time.Duration
}

type shellCompletionNotice struct {
	scope  conversation.ShellJobScope
	event  conversation.ShellCompletion
	turnID int64
}

func withTopicShellCompletions(ctx context.Context, store shellCompletionStore, key conversation.Key) context.Context {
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
	id, events, err := c.store.ClaimShellExits(ctx, scope, 0, 1)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	c.signal()
	return &shellCompletionNotice{scope: scope, event: events[0], turnID: id}, nil
}

func (c *topicShellCompletions) withSource(ctx context.Context, queue *topicInbox, scope conversation.ShellJobScope, claimed func([]conversation.ShellCompletion)) context.Context {
	if c == nil {
		return ctx
	}
	return conversation.WithRecordedShellCompletionSource(ctx, func(ctx context.Context, id int64, limit int) ([]conversation.ShellCompletion, error) {
		if queue.nextIsReset() {
			return nil, nil
		}
		_, events, err := c.store.ClaimShellExits(ctx, scope, id, limit)
		if len(events) == limit {
			c.signal()
		}
		if len(events) != 0 && claimed != nil {
			claimed(events)
		}
		return events, err
	})
}

func reportShellCompletion(report func(progressLine), event conversation.ShellCompletion) {
	if line := turnprogress.ShellCompletionLine(event); line != "" {
		report(progressLine{text: line, literal: true})
	}
}

func serveShellCompletion(ctx context.Context, b *bot.Bot, session *conversation.Session, queue *topicInbox, notice *shellCompletionNotice, active *pendingQuestion, logger *zap.Logger, media *mediaTransport) {
	turnID := generatedid.New(generatedid.Turn)
	ctx = queue.beginDebugTurn(ctx, 0, turnID)
	defer queue.finishDebugTurn()
	logger = logger.With(zap.String("turn_id", turnID))
	ctx, turn := startTelegramTurn(ctx, b, notice.scope.Key, "telegram.shell_completion", turnID)
	queue.debugTrace(ctx)
	jobLog := logger.With(zap.Int64("sqlite_turn_id", notice.turnID),
		zap.Int64("chat_id", notice.scope.ChatID), zap.Int("thread_id", notice.scope.ThreadID))
	jobIDs := []string{notice.event.ID}
	logOutcome := func(message string, fields ...zap.Field) {
		for _, id := range jobIDs {
			jobLog.With(zap.String("job_id", id)).Debug(message, fields...)
		}
	}
	var err error
	savedFinal, completed := false, false
	defer func() {
		if conversation.IsShutdown(ctx) && !completed {
			err = conversation.ErrShutdown
			markTopicInterrupted(ctx, turnID, notice.turnID)
		}
		turn.End(err)
	}()

	// This turn has no timer source. Keep pending timer notices with the
	// turn that can claim them and give this completion its own progress.
	progressCtx, stopProgress := conversation.FinalDelivery(ctx, true)
	defer stopProgress()
	progress := startProgressSegment(progressCtx, b, notice.scope.Key, nil, "", false)
	reportShellCompletion(progress.reportLine, notice.event)
	modelCtx, cancel := context.WithCancel(ctx)
	modelCtx = tools.WithActivitySink(modelCtx, progress.reportActivity)
	modelCtx = tools.WithInvalidToolCallSink(modelCtx, progress.reportInvalidTool)
	var silentReason string
	completions := shellCompletionsIn(ctx)
	recovery, _ := ctx.Value(recoveryWorkKey{}).(recoveryWork)
	owns := func(request context.Context) bool {
		if completions == nil || completions.store == nil || completions.key != notice.scope.Key ||
			(recovery.authorized != nil && !recovery.authorized(request)) {
			return false
		}
		generation, err := completions.store.ShellGeneration(request, notice.scope.Key)
		return err == nil && generation == notice.scope.Generation
	}
	modelCtx = tools.WithScopedShellCompletion(modelCtx, owns)
	tickers := tickersIn(ctx)
	if tickers != nil && tickers.key != notice.scope.Key {
		tickers = nil
	}
	modelCtx = tools.WithTurnInputObserver(modelCtx, func(ctx context.Context) tools.WaitReason {
		return queue.waitFor(ctx, tickers, true, active, logger)
	})
	modelCtx = conversation.WithSavedFinalObserver(modelCtx, func() { savedFinal = true })
	modelCtx = tools.WithDoNothing(modelCtx, func(reason string) { silentReason = reason })
	if shells := backgroundShellsIn(ctx); shells != nil {
		modelCtx = shells.WithTools(modelCtx, notice.scope, func() bool { return true })
	}
	if tickers != nil && completions != nil && completions.key == notice.scope.Key {
		modelCtx = tools.WithTickerManager(modelCtx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
			if !owns(ctx) {
				return conversation.TickerResult{}, errors.New("shell session is unavailable or has changed; continue without changing timers")
			}
			return tickers.manage(ctx, cmd)
		})
	}
	modelCtx = completions.withSource(modelCtx, queue, notice.scope, func(events []conversation.ShellCompletion) {
		for _, event := range events {
			jobIDs = append(jobIDs, event.ID)
			reportShellCompletion(progress.reportLine, event)
		}
	})
	reply := finalReply{authorizeSend: owns}
	var attachments *mediaTransport
	var review *conversation.DeliveryReview
	if media != nil {
		inputs, guard := completionAttachments(modelCtx, queue, notice, completions, owns)
		if guard != nil {
			attachments, reply.attachmentGuard = media, guard
			review = guard.review
			modelCtx = conversation.WithDeliveryReview(conversation.WithResumedDelivery(modelCtx, inputs), review)
		}
	}
	modelCtx = conversation.WithFinalReplyPartsFilter(modelCtx, func(prefix, text string) string {
		if text == "" {
			prefix, _, _ = review.FilterParts(prefix, "")
			return prefix
		}
		// A newly claimed unrelated event cannot authorize delivery.
		prefix, text, permitted := review.FilterParts(prefix, text)
		if !permitted || len(jobIDs) != 1 {
			return prefix + reply.prepareAttachments(text, nil)
		}
		return prefix + reply.prepareAttachments(text, attachments)
	})
	reply.text, err = session.ReplyToClaimedShellCompletion(modelCtx, notice.turnID, notice.event)
	cancel()
	if err == nil && silentReason != "" {
		progress.reportSilentCompletion(silentReason)
	}
	progress.finish().log(logger)
	if err != nil {
		logOutcome("shell completion delivery skipped", zap.String("reason", "completion_model_failed"), zap.Error(err))
		if ctx.Err() == nil {
			reason, _ := turnErrorDetails(err)
			logTurnError(logger, "Shell completion turn failed", err, reason, time.Now())
		}
		return
	}
	if silentReason != "" {
		logOutcome("shell completion delivery skipped", zap.String("reason", "model_silent"))
		completed = true
		return
	}
	queue.debugPhase(debugSend)
	delivery, releaseDelivery := conversation.FinalDelivery(ctx, savedFinal)
	defer releaseDelivery()
	if !owns(delivery) {
		logOutcome("shell completion delivery skipped", zap.String("reason", "scope_authorization_failed"))
		return
	}
	if len(reply.attachments) != 0 && !savedFinal {
		reply.attachments = nil
		reply.attachmentNotice = attachmentResumePaused
	}
	var attempted bool
	reply.onSendResult = func(message *models.Message, err error) {
		attempted = true
		if err != nil || message == nil {
			logOutcome("shell completion delivery unconfirmed", zap.Error(err))
			return
		}
		logOutcome("shell completion delivery acknowledged", zap.Int("message_id", message.ID))
	}
	completed = deliverTurn(delivery, b, notice.scope.Key, "answer", reply, nil, turnID, logger)
	if !attempted && len(reply.attachments) == 0 {
		logOutcome("shell completion delivery skipped", zap.String("reason", "delivery_not_started"), zap.Error(delivery.Err()))
	}
}

func quoteEventInput(text string) (string, bool) {
	text, ticker := conversation.QuoteTickerInput(text)
	text, shell := conversation.QuoteShellCompletionInput(text)
	return text, ticker || shell
}
