package feishu

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

const shellCompletionPostPrefix = "shell_completion\x00"

// Keep the wake pinned so any events beyond the request budget can still be
// delivered independently. Claiming and recording in the current turn is atomic.
func (turn queuedTurnContext) withShellCompletions(ctx context.Context, mapping feishuMapping, b bot, claimed *bool, progress *progressHistory) context.Context {
	if turn.inbox == nil || turn.scope != mapping.Scope {
		return ctx
	}
	return conversation.WithRecordedShellCompletionSource(ctx, func(ctx context.Context, id int64, limit int) ([]conversation.ShellCompletion, error) {
		turn.inbox.mu.Lock()
		l := turn.lane
		ready := len(l.wakes) != 0 && l.wakes[0].ahead == 0 && l.wakes[0].work.shell != nil && *l.wakes[0].work.shell == mapping
		turn.inbox.mu.Unlock()
		if !ready || !b.matchesAuthorizedScope(ctx, mapping.Key, mapping.Scope) {
			return nil, nil
		}
		generation, err := b.scoped.History.ShellGeneration(ctx, mapping.Key)
		if err != nil {
			return nil, err
		}
		_, events, err := b.scoped.History.ClaimShellExits(ctx, conversation.ShellJobScope{Key: mapping.Key, Generation: generation}, id, limit)
		*claimed = *claimed || len(events) > 0
		for _, event := range events {
			progress.appendShellCompletion(time.Now(), event)
		}
		return events, err
	})
}

func (b bot) shellCompletionTurn(ctx context.Context, mapping feishuMapping) {
	queueTurn, _ := ctx.(queuedTurnContext)
	ctx = conversation.WithFeishuShellCompletionHistory(servicelog.InheritLogger(conversation.InheritShutdown(turnContext{ctx}, ctx), ctx))
	b.logger = b.logger.With(zap.String("version", b.telemetry.BuildVersion))
	var claimed bool
	err := b.deliverScopedShellCompletion(ctx, mapping, queueTurn, &claimed)
	if claimed {
		completed := err == nil
		queueTurn.observeShutdown(ctx, &completed)
	}
	if err != nil && ctx.Err() == nil {
		b.logger.Warn("Feishu shell completion delivery failed")
	} else if claimed && err == nil {
		b.logger.Info("Feishu shell completion turn completed")
	}
}

func (b *bot) deliverScopedShellCompletion(ctx context.Context, mapping feishuMapping, queueTurn queuedTurnContext, claimed *bool) error {
	session, key, release, err := b.bindSession(ctx, mapping.Scope, true)
	if err != nil {
		return err
	}
	defer release()
	if key != mapping.Key {
		return errors.New("shell completion mapping changed")
	}
	generation, err := b.scoped.History.ShellGeneration(ctx, key)
	if err != nil {
		return err
	}
	id, events, err := b.scoped.History.ClaimShellExits(ctx, conversation.ShellJobScope{Key: key, Generation: generation}, 0, 1)
	if err != nil || len(events) == 0 {
		return err
	}
	*claimed = true
	turnID := generatedid.New(generatedid.Turn)
	if queueTurn.recovery != nil {
		queueTurn.recovery.turnID = turnID
	}
	ctx = servicelog.WithTurn(ctx, turnID)
	b.logger = b.logger.With(zap.String("turn_id", turnID))
	tracker := queueTurn.debugTracker()
	ctx = withDebugTracker(tracker.Begin(ctx, "", turnID), tracker)
	tracker.ObserveRow(id)
	tracker.SetPhase(busyturn.Store)
	progress := new(progressHistory)
	ctx, reportSilentCompletion, finish := b.startShellCompletionProgress(ctx, mapping, queueTurn, events[0], progress)
	defer finish()
	var reactions sync.WaitGroup
	defer reactions.Wait()
	ctx, inputOptions := b.withFollowUpImages(ctx, key, mapping.Scope, &reactions, turnInputOptions{
		checkpointOnly: true,
		inspectFile: func(ctx context.Context, in incoming) incoming {
			return b.inspectFileCandidate(ctx, in, key, mapping.Scope)
		},
		report:            b.followUpReporter(ctx, progress, &reactions),
		reportFileFailure: b.followUpFileFailureReporter(ctx, &reactions),
		reportCompact: func(err error) {
			if err != nil && !errors.Is(err, conversation.ErrRequestPrefixUnchanged) {
				progress.append(time.Now(), "上下文压缩失败，将尝试使用原历史发送本批消息。", false)
			}
		},
	})
	ctx = queueTurn.withTurnInput(ctx, mapping.Scope, inputOptions)
	// Finish the best-effort card after the formal delivery attempt, or on
	// silent/error completion. A slow card must not consume its send budget.
	return b.replyToClaimedShellCompletion(context.WithValue(ctx, resumedArtifactQueueKey{}, queueTurn), mapping, session, id, events[0], generation, turnID, reportSilentCompletion)
}

func (b bot) startShellCompletionProgress(ctx context.Context, mapping feishuMapping, turn queuedTurnContext, event conversation.ShellCompletion, progress *progressHistory) (context.Context, func(string), func()) {
	if b.cards == nil || b.cards.create == nil || turnprogress.ShellCompletionLine(event) == "" {
		return ctx, func(string) {}, func() {}
	}
	cards := *b.cards
	cards.beforeCreate = func(request context.Context) error {
		return b.scoped.Authorize(request, feishuIdentity(mapping.Scope), mapping.Key)
	}
	cards.beforeUpdate = cards.beforeCreate
	b.cards = &cards
	progress.appendShellCompletion(time.Now(), event)
	observed, reportSilentCompletion, finish := b.startProgressHistoryFor(ctx, mapping.Scope.ChatID, progressSource{shellJobID: event.ID}, progress, false)
	return observed, reportSilentCompletion, func() {
		receipt := finish(nil)
		if turn.recovery != nil && receipt.MessageID != "" {
			turn.recovery.progress = receipt
		}
	}
}

func (b bot) replyToClaimedShellCompletion(ctx context.Context, mapping feishuMapping, session *conversation.Session, id int64, event conversation.ShellCompletion, generation int64, turnID string, reportSilentCompletion func(string)) error {
	var silentReason string
	modelCtx := tools.WithDoNothing(tools.WithNativeBindingsOnly(ctx), func(reason string) { silentReason = reason })
	bound, err := b.bindTickers(ctx, mapping.Key, mapping.Scope)
	if err != nil {
		servicelog.Debug(ctx, "shell completion delivery skipped", zap.String("job_id", event.ID),
			zap.String("stage", "bind_tickers"), zap.String("reason", "scope_authorization_failed"), zap.Error(err))
		return err
	}
	jobScope := conversation.ShellJobScope{Key: mapping.Key, Generation: generation}
	verifyScope := func(ctx context.Context) error {
		current, err := bound.ShellGeneration(ctx, mapping.Key)
		if err != nil {
			return err
		}
		if current != generation {
			return errors.New("shell session has changed")
		}
		return nil
	}
	modelCtx = tools.WithTickerManager(modelCtx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
		if err := verifyScope(ctx); err != nil {
			return conversation.TickerResult{}, errors.New("shell session is unavailable or has changed")
		}
		return cmd.Execute(ctx, bound, mapping.Key, time.Now())
	})
	modelCtx = b.bindShellQuery(modelCtx, jobScope, mapping.Scope)
	modelCtx = tools.WithFeishuFileTools(modelCtx, b.registry, func(ctx context.Context) bool {
		return verifyScope(ctx) == nil
	})
	if b.scopedShells != nil {
		modelCtx = b.scopedShells.WithFeishuExecution(modelCtx, jobScope, func() bool {
			return b.authorizes(mapping.Scope)
		}, verifyScope)
	}
	// Keep typed image replay without implicitly binding image tools.
	images, err := b.scopedImages(ctx, mapping.Key, mapping.Scope)
	b.warnImageReplay(err)
	modelCtx = conversation.WithImageReplayOnly(conversation.WithImageStore(modelCtx, images))
	savedFinal := false
	modelCtx = conversation.WithSavedFinalObserver(modelCtx, func() { savedFinal = true })
	modelCtx = conversation.WithPreservedReplyWhitespace(modelCtx)
	attachments, source, inputs, stillCurrent, review := b.resumedShellArtifacts(ctx, mapping, jobScope, event.ID)
	modelCtx = conversation.WithDeliveryReview(conversation.WithResumedDelivery(modelCtx, inputs), review)
	modelCtx = conversation.WithFinalReplyPartsFilter(modelCtx, func(prefix, text string) string {
		if text == "" {
			prefix, _, _ = review.FilterParts(prefix, "")
			return prefix
		}
		prefix, text, permitted := review.FilterParts(prefix, text)
		if attachments == nil || !permitted {
			return prefix + stripArtifactDirectives(text)
		}
		return prefix + attachments.filter(text)
	})
	reply, err := session.ReplyToClaimedShellCompletion(modelCtx, id, event)
	if err != nil || silentReason != "" {
		reason := "model_silent"
		if err != nil {
			reason = "completion_model_failed"
		} else if reportSilentCompletion != nil {
			reportSilentCompletion(silentReason)
		}
		servicelog.Debug(ctx, "shell completion delivery skipped", zap.String("job_id", event.ID), zap.String("reason", reason), zap.Error(err))
		return err
	}

	delivery, releaseDelivery := conversation.FinalDelivery(ctx, savedFinal)
	defer releaseDelivery()
	if err := verifyScope(delivery); err != nil {
		servicelog.Debug(ctx, "shell completion delivery skipped", zap.String("job_id", event.ID), zap.String("reason", "scope_authorization_failed"), zap.Error(err))
		return err
	}
	if err := delivery.Err(); err != nil {
		servicelog.Debug(ctx, "shell completion delivery skipped", zap.String("job_id", event.ID), zap.String("reason", "delivery_context_ended"), zap.Error(err))
		return err
	}
	// Job IDs are durable and unique in the store. Keep their send keys
	// independent of inbound message IDs and timer turn IDs.
	debugTracker(ctx).SetPhase(busyturn.Send)
	servicelog.Debug(ctx, "shell completion delivery started", zap.String("job_id", event.ID), zap.String("chat_id", mapping.Scope.ChatID))
	delivery = context.WithValue(delivery, finalPostReceiptKey{}, true)
	postKey := shellCompletionPostPrefix + event.ID
	authorized := func(request context.Context) bool {
		return b.matchesAuthorizedScope(request, mapping.Key, mapping.Scope) && verifyScope(request) == nil
	}
	send := func(request context.Context, key, content string) error {
		if !authorized(request) {
			return errArtifactRejected
		}
		return b.shellPost(request, mapping.Scope.ChatID, key, content)
	}
	reply = stripArtifactDirectives(reply)
	if attachments != nil && len(attachments.files) != 0 && savedFinal && stillCurrent(delivery) {
		sender := b
		sender.reply = func(request context.Context, _ incoming, content string) error {
			return send(request, postKey, content)
		}
		err = sender.deliverArtifacts(delivery, source, reply, attachments, func() bool {
			return stillCurrent(delivery) && authorized(delivery)
		})
	} else {
		if attachments != nil && len(attachments.files) != 0 {
			reply = appendResumedArtifactHold(reply)
		}
		err = send(delivery, postKey, richText(reply))
	}
	if err != nil {
		noticeKey := "shell-error:" + event.ID
		b.reportReplyDeliveryFailure(delivery, mapping.Scope.ChatID, noticeKey, turnID, err, authorized,
			func(request context.Context, content string) error { return send(request, noticeKey, content) })
	}
	return err
}
