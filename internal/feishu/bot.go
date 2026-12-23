package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/model"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/vision"
)

type replyFunc func(ctx context.Context, in incoming, content string) error

type bot struct {
	cfg          config.Feishu
	notices      *accessNotices
	storage      *sqlite.Channels
	scoped       *sqlite.ChannelSession
	scopedJobs   *sqlite.ChannelJobs
	scopedShells *tools.BackgroundShells
	model        conversation.Model
	reply        replyFunc
	artifactAPI  *lark.Client
	timerPost    func(context.Context, string, string, string) error
	shellPost    func(context.Context, string, string, string) error
	notice       replyFunc
	telemetry    Telemetry
	react        func(context.Context, string)
	cards        *progressCards
	questions    *questions
	menus        *commandMenus
	logger       *zap.Logger
	loadMemory   func(context.Context) string
	registry     *tools.Registry
	images       *imageIngress
	files        *fileIngress
}

func (b bot) receiver(q *inbox) func(context.Context, *larkim.P2MessageReceiveV1) error {
	return func(ctx context.Context, evt *larkim.P2MessageReceiveV1) error {
		if q.restoreReady != nil {
			select {
			case <-q.restoreReady:
			case <-ctx.Done():
				return ctx.Err()
			case <-q.ctx.Done():
				return q.ctx.Err()
			}
		}
		in, notice := classifyMessage(b.cfg, evt)
		if in.sticker {
			servicelog.Debug(q.ctx, "Feishu unsupported inbound message", zap.String("message_id", in.id), zap.String("chat_id", in.chat), zap.String("message_type", "sticker"))
			return nil
		}
		if in.id != "" {
			if scopeFor(b.cfg, in) != scopeFor(q.cfg, in) {
				return nil
			}
			if q.journal != nil && journaledInput(in, evt) {
				snapshot, err := pendingTextPayload(evt)
				if err != nil {
					return err
				}
				in.pendingNative = string(snapshot)
			}
			err := q.submit(ctx, in)
			if !errors.Is(err, errIncognitoResetNotSaved) || b.notice == nil {
				return err
			}
			if authErr := b.authorizeIdentity(ctx, feishuIdentity(scopeFor(b.cfg, in))); authErr != nil {
				return err
			}
			// The original message was rejected before dispatch. Acknowledge the
			// platform event only after giving the user a concrete recovery path.
			request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
			defer cancel()
			return b.notice(request, in, plainPost(promptmenu.AdmissionRejected))
		}
		if notice.id != "" && b.notices != nil {
			b.notices.submit(notice)
		}
		return nil
	}
}

// Feishu turn roots inherit cancellation and deadlines but no platform values,
// including any recorder or span on the parent context.
type turnContext struct{ context.Context }

func (turnContext) Value(any) any { return nil }

func (b bot) turn(ctx context.Context, in incoming) {
	b.serveTurn(ctx, in, nil)
}

func (b bot) serveTurn(ctx context.Context, in incoming, restart *feishuScope) {
	queueTurn, _ := ctx.(queuedTurnContext)
	ctx = conversation.WithFeishuShellCompletionHistory(servicelog.InheritLogger(conversation.InheritShutdown(turnContext{ctx}, ctx), ctx))
	ctx = model.WithProviderOriginalLimit(ctx, maxArtifactFile)
	scope := scopeFor(b.cfg, in)
	var handoff *conversation.Recovery
	if restart != nil {
		scope = *restart
		if queueTurn.recovery != nil {
			handoff = queueTurn.recovery.handoff
		}
	}
	if ctx.Err() != nil {
		if restart == nil && queueTurn.recovery != nil && conversation.IsShutdown(ctx) {
			queueTurn.recovery.dropped = appendFeishuDropped(nil, in)
		} else if restart != nil && queueTurn.recovery != nil && conversation.IsShutdown(ctx) {
			queueTurn.recovery.interrupted = true
		}
		if handoff != nil {
			handoff.LogResumeTurnSkipped(ctx, "", "channel_entry", "context_canceled")
		}
		return
	}
	completed := false
	if in.command == "" {
		defer queueTurn.observeShutdown(ctx, &completed)
	}
	if !b.authorizes(scope) || (restart == nil && !in.group && !in.privateAuthorized) ||
		(restart != nil && !queueTurn.owns(ctx, scope)) {
		if handoff != nil {
			handoff.LogResumeTurnSkipped(ctx, "", "channel_entry", "not_authorized_or_not_owner")
		}
		return
	}
	turnID := generatedid.New(generatedid.Turn)
	if queueTurn.recovery != nil {
		queueTurn.recovery.turnID = turnID
	}
	b.logger = b.logger.With(zap.String("turn_id", turnID), zap.String("version", b.telemetry.BuildVersion))
	name := "feishu.turn"
	if in.command != "" {
		name = "feishu." + string(in.command)
	}
	tracker := queueTurn.debugTracker()
	ctx = tracker.Begin(b.telemetry.Recorder.Context(ctx), in.id, turnID)
	ctx = withDebugTracker(ctx, tracker)
	ctx, turn := tracing.StartTurn(ctx, name, turnID)
	tracker.Trace(ctx)
	outcome := errTurnFailed
	defer func() { turn.End(outcome) }()

	tracker.SetPhase(busyturn.Store)
	session, key, release, err := b.bindSession(ctx, scope, restart != nil)
	if err != nil {
		b.logger.Warn("Feishu history unavailable", zap.Error(err))
		if handoff != nil {
			handoff.LogResumeTurnSkipped(ctx, turnID, "bind_session", "session_unavailable")
		}
		if in.hasFileCandidate() {
			b.reportFileFailure(ctx, in, true)
		}
		return
	}
	defer release()
	if in.command == "" || in.command == chatcommands.Compact {
		if outcome = b.scoped.History.AwaitPromptSelection(ctx, key); outcome != nil {
			if restart == nil && conversation.IsShutdown(ctx) {
				// No model turn has started. The journal owns durable inputs;
				// only report non-durable inputs as dropped at shutdown.
				completed = true
				if queueTurn.recovery != nil {
					queueTurn.recovery.dropped = appendFeishuDropped(queueTurn.recovery.dropped, in)
				}
			}
			return
		}
	}
	if in.command != "" {
		outcome = b.serveCommand(ctx, in, key, session)
		return
	}
	if restart != nil && (!queueTurn.owns(ctx, scope) || !b.matchesAuthorizedScope(ctx, key, scope)) {
		if handoff != nil {
			handoff.LogResumeTurnSkipped(ctx, turnID, "after_bind", "not_authorized_or_not_owner")
		}
		return
	}
	if restart == nil {
		tracing.TurnInput(ctx, in.text)
	}
	tracker.SetPhase(busyturn.Input)
	inspectFile := func(ctx context.Context, in incoming) incoming {
		return b.inspectFileCandidate(ctx, in, key, scope)
	}
	if in.unresolvedFileQuote() {
		in = inspectFile(ctx, in)
		if in.discardUnverifiedFileQuote() {
			b.reportFileFailure(ctx, in, in.text == "" && !in.image)
		}
		if ctx.Err() != nil {
			return
		}
	}
	var reactions sync.WaitGroup
	defer reactions.Wait()
	fileReactionAttempted := false
	beforeFileDownload := func() {
		if restart == nil && in.questionClick == nil && !fileReactionAttempted {
			fileReactionAttempted = true
			b.reactToMessage(ctx, &reactions, in.id)
			reactions.Wait()
		}
	}
	var inboundFiles []stagedFeishuFile
	filesCommitted := false
	if in.download == nil && in.extended != nil {
		inboundFiles, err = b.stageExtendedInbound(ctx, in, key, scope)
		if errors.Is(err, errFileAlreadyReceived) {
			completed, outcome = true, nil
			return
		}
		if err != nil {
			b.reportExtendedInboundFailure(ctx, in, err)
			return
		}
		defer func() { releaseExtendedFiles(inboundFiles, filesCommitted) }()
	}
	if in.download == nil && in.extended == nil && in.hasFileCandidate() {
		fileBodies := []*string{in.fileBody}
		if in.hasPostFiles() {
			fileBodies = in.postMedia.fileBodies
		}
		fileCtx := ctx
		if len(fileBodies) > 1 {
			batch, cancel := context.WithTimeout(ctx, fileDownloadLimit)
			defer cancel()
			fileCtx = batch
		}
		for part, body := range fileBodies {
			resource := in
			resource.fileBody = body
			attachment, fileErr := b.ingestFile(fileCtx, resource, key, scope, part, beforeFileDownload)
			if errors.Is(fileErr, errFileAlreadyReceived) {
				completed = true
				outcome = nil
				return
			}
			if fileErr != nil {
				b.reportFileFailure(ctx, in, true)
				return
			}
			inboundFiles = append(inboundFiles, attachment)
			if !attachment.reused {
				defer attachment.release()
				defer func() {
					if !filesCommitted && attachment.root.Remove(attachment.ref) != nil {
						b.logger.Warn("Feishu uncommitted file cleanup failed")
					}
				}()
			}
		}
	}
	if restart == nil && in.postNotice != "" {
		request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
		defer cancel()
		tracker.SetPhase(busyturn.Send)
		outcome = b.reply(request, in, richText(in.postNotice))
		completed = outcome == nil
		if outcome != nil {
			b.reportFinalFailure(outcome)
		}
		return
	}
	if restart == nil && in.modelText() == "" && len(inboundFiles) == 0 && !in.image {
		completed = true
		outcome = nil
		return
	}
	bindShellQuery := b.prepareShellQuery(ctx, key, scope)
	workspace := b.imageImportWorkspace(scope)
	images, imageErr := b.turnImages(ctx, key, scope, in.image || workspace != "")
	var imageIDs []string
	if images != nil && in.image {
		if queueTurn.compactBatch != nil {
			request, cancel := context.WithTimeout(ctx, imageRequestLimit)
			imageIDs, imageErr = b.ingestInboundImages(request, in, images)
			cancel()
		} else {
			imageIDs, imageErr = b.ingestInboundImages(ctx, in, images)
		}
	}
	if in.image && imageErr == nil && len(imageIDs) == 0 {
		imageErr = errImageUnavailable
	}
	if imageErr != nil && in.image {
		if ctx.Err() != nil {
			return
		}
		b.logger.Warn("Feishu inbound image unavailable")
		if queueTurn.compactBatch != nil {
			// The head supplies the initial user message, but its missing image
			// must not discard the already detached remainder of this batch.
			failedImage := in
			reactions.Go(func() { b.reportMissingBatchImage(ctx, key, scope, failedImage) })
			in.fileNote = strings.TrimSpace(in.fileNote + "\n" + followUpMissingImage)
			imageIDs, imageErr = nil, nil
		} else {
			noticeCtx, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
			defer cancel()
			tracker.SetPhase(busyturn.Send)
			notice := imageFailureNotice
			if in.postMedia != nil && len(in.postMedia.imageKeys) > 1 {
				notice = postImagesFailureNotice
			}
			if b.reply(noticeCtx, in, richText(notice)) != nil {
				b.logger.Warn("Feishu image notice failed")
			}
			return
		}
	}

	b.warnImageReplay(imageErr)
	if restart == nil && b.questions != nil && in.questionClick == nil {
		b.questions.close(ctx, scope)
	}

	progress := new(progressHistory)
	progressBot := b
	sourceID := in.id
	if restart == nil {
		if in.questionClick == nil && !fileReactionAttempted {
			b.reactToMessage(ctx, &reactions, in.id)
		}
	} else {
		progressBot.cards = b.recoveryTurnCards(scope, turnID)
		sourceID = ""
	}
	modelCtx, reportSilentCompletion, finishProgress := progressBot.startProgressHistory(ctx, scope.ChatID, sourceID, progress, false)
	finish := sync.OnceFunc(func() {
		receipt := finishProgress(nil)
		if queueTurn.recovery != nil && receipt.MessageID != "" {
			queueTurn.recovery.progress = receipt
		}
	})
	defer finish()
	savedFinal := false
	modelCtx = conversation.WithSavedFinalObserver(modelCtx, func() { savedFinal = true })
	modelCtx = conversation.WithPreservedReplyWhitespace(modelCtx)
	modelCtx = tools.WithSkillLoading(modelCtx, b.registry)
	modelCtx = b.withFileTools(modelCtx, key, scope)
	if restart != nil || !in.image && !in.quotedTimer {
		modelCtx = b.bindScopedShellExecution(modelCtx, key, scope)
	}
	modelCtx = bindShellQuery(modelCtx)
	var questionDelivered bool
	if restart == nil && b.questions != nil {
		var number int
		modelCtx = tools.WithFeishuQuestion(modelCtx, func(ctx context.Context, spec tools.TelegramQuestion) error {
			number++
			err := b.questions.ask(ctx, in, number, spec)
			questionDelivered = err == nil
			if questionDelivered {
				tracing.TurnOutput(ctx, spec.HistoryText())
			}
			return err
		})
	}
	var silentReason string
	modelCtx = b.turnTools(modelCtx, images, &silentReason)
	modelCtx = b.bindImageImport(modelCtx, scope, key, images, workspace, nil)
	var bound *scopedTurnTickers
	if b.scoped != nil {
		bound, err = b.bindTickers(ctx, key, scope)
		if err != nil && ctx.Err() == nil {
			b.logger.Warn("Feishu timer scope unavailable")
		}
	}
	var timerSource *scopedTurnTickers
	if restart == nil && b.timerPost != nil {
		timerSource = bound
	}
	var claimedShell bool
	if bound != nil {
		bound.claimed = func(_ int64, events []conversation.TickerEvent) {
			progress.appendTickers(time.Now(), events)
		}
	}
	var attachments *artifactTurn
	var artifactSource incoming
	var artifactCurrent func(context.Context) bool
	var restartReview *conversation.DeliveryReview
	var restartSavedSources []string
	var restartEvaluated int64
	modelCtx = conversation.WithSavedFollowUpTurnObserver(modelCtx, func(id int64) { restartEvaluated = id })
	if restart != nil && b.timerPost != nil {
		var authored []conversation.AuthoredInput
		origin, generation := handoff.ClaimedOrigin()
		attachments, artifactSource, authored, artifactCurrent = b.resumedArtifacts(ctx,
			feishuMapping{Key: key, Scope: scope}, conversation.ShellJobScope{Key: key, Generation: generation},
			origin, "\x00restart\x00"+turnID, queueTurn, func(request context.Context) bool {
				return queueTurn.owns(request, scope)
			}, &restartReview)
		modelCtx = conversation.WithDeliveryReview(conversation.WithResumedDelivery(modelCtx, authored), restartReview)
	}
	if restart == nil && b.artifactAPI != nil && workspace != "" {
		dataRoot, _ := b.scoped.FeishuDataRoot(ctx)
		attachments = newArtifactTurn(workspace, dataRoot, scope, in)
	}
	var finalSegment tracing.FinalSegment
	modelCtx = conversation.WithFinalReplyPartsFilter(modelCtx, func(prefix, text string) string {
		if text == "" {
			prefix, _, _ = restartReview.FilterParts(prefix, "")
			return finalSegment.Join(prefix, "")
		}
		if restart != nil {
			var permitted bool
			prefix, text, permitted = restartReview.FilterParts(prefix, text)
			if !permitted {
				return finalSegment.Join(prefix, stripArtifactDirectives(text))
			}
		}
		if restart != nil && b.timerPost != nil && len(restartSavedSources) != 0 {
			origin, generation := handoff.ClaimedOrigin()
			attachments, artifactSource, _, artifactCurrent = b.resumedArtifactsReviewed(ctx,
				feishuMapping{Key: key, Scope: scope}, conversation.ShellJobScope{Key: key, Generation: generation},
				origin, "\x00restart\x00"+turnID, queueTurn, func(request context.Context) bool {
					return queueTurn.owns(request, scope)
				}, restartEvaluated, restartSavedSources, nil, restartReview)
		}
		if attachments == nil {
			return finalSegment.Join(prefix, stripArtifactDirectives(text))
		}
		return finalSegment.Join(prefix, attachments.filter(text))
	})
	modelCtx, inputOptions := b.withFollowUpImages(modelCtx, key, scope, &reactions, turnInputOptions{
		pendingID: in.pendingID,
		reportCompact: func(err error) {
			if err != nil && !errors.Is(err, conversation.ErrRequestPrefixUnchanged) {
				progress.append(time.Now(), "上下文压缩失败，将尝试使用原历史发送本批消息。", false)
			}
		},
		bound: timerSource, inspectFile: inspectFile,
		report:            b.followUpReporter(ctx, progress, &reactions),
		reportFileFailure: b.followUpFileFailureReporter(ctx, &reactions),
		observeFollowUp: func(in incoming) {
			if restart == nil && attachments != nil {
				attachments.observe(in)
			}
		},
		observeSavedInput: func(in incoming) {
			if restart != nil && scopeFor(b.cfg, in) == scope && in.authoredInput().Bounded() != nil {
				restartSavedSources = append(restartSavedSources, in.id)
			}
		},
	})
	modelCtx = queueTurn.withTurnInput(modelCtx, scope, inputOptions)
	if bound != nil {
		modelCtx = bindTickerManager(modelCtx, key, bound)
	}
	var reply string
	if restart != nil {
		if !queueTurn.owns(ctx, scope) || !b.matchesAuthorizedScope(ctx, key, scope) {
			if handoff != nil {
				handoff.LogResumeTurnSkipped(ctx, turnID, "before_reply", "not_authorized_or_not_owner")
			}
			return
		}
		if handoff != nil {
			handoff.LogResumeTurn(ctx, turnID)
		}
		modelCtx = tools.WithRecoveryTools(modelCtx, func(ctx context.Context) bool {
			return queueTurn.owns(ctx, scope) && b.matchesAuthorizedScope(ctx, key, scope)
		})
		reply, err = session.ReplyAfterRestart(modelCtx, b.telemetry.BuildVersion)
	} else {
		modelCtx = queueTurn.withShellCompletions(modelCtx, feishuMapping{Key: key, Scope: scope}, b, &claimedShell, progress)
		modelCtx = conversation.WithReplyTarget(modelCtx, in.questionContext)
		modelCtx = conversation.WithInitialAuthoredInput(modelCtx, in.authoredInput())
		if in.download == nil && in.extended != nil {
			var refs []sqlite.MediaPart
			var notes []string
			for _, attachment := range inboundFiles {
				if attachment.ref != "" {
					refs = append(refs, sqlite.MediaPart{MessageKey: in.id, Part: len(refs), Kind: "document", FileRef: new(attachment.ref)})
				}
				notes = append(notes, attachment.text)
			}
			input := conversation.UserInput{Text: in.text, NativeReplyID: in.nativeReplyID}
			reply, err = session.ReplyWithAttachmentInput(modelCtx, input, strings.Join(notes, "\n\n"),
				func(ctx context.Context, key conversation.Key, input conversation.UserInput, target string) (int64, error) {
					id, err := b.scoped.BeginFeishuExtendedMediaTurn(ctx, key, input, target, refs)
					filesCommitted = err == nil
					return id, err
				})
		} else if len(inboundFiles) != 0 {
			input := conversation.UserInput{Text: in.text, NativeReplyID: in.fileParent}
			var notes []string
			for _, attachment := range inboundFiles {
				notes = append(notes, attachment.text)
			}
			reply, err = session.ReplyWithMediaInput(modelCtx, input, strings.Join(notes, "\n\n"), imageIDs, images,
				func(ctx context.Context, key conversation.Key, input conversation.UserInput, target string) (int64, error) {
					var id int64
					var err error
					if in.hasPostFiles() {
						parts := in.postMedia.parts(in.id, inboundFiles, imageIDs)
						id, err = b.scoped.BeginFeishuMediaTurn(ctx, key, input, target, parts)
					} else if inboundFiles[0].reused {
						id, err = b.scoped.BeginFeishuQuotedFileTurn(ctx, key, input, target, in.id, inboundFiles[0].ref)
					} else {
						id, err = b.scoped.BeginFeishuFileTurn(ctx, key, input, target, in.id, inboundFiles[0].ref)
					}
					filesCommitted = err == nil
					return id, err
				})
		} else if len(imageIDs) != 0 {
			reply, err = session.ReplyWithImageIDs(modelCtx, in.modelText(), imageIDs, images)
		} else {
			reply, err = session.ReplyWithInput(modelCtx, conversation.UserInput{Text: in.modelText(), NativeReplyID: in.nativeReplyID})
		}
	}
	if questionDelivered {
		completed = err == nil
		outcome = err
		if err != nil {
			b.logger.Warn("Feishu question delivered but turn did not finish")
		}
		return
	}
	if err != nil {
		outcome = err
		if restart == nil {
			b.reportModelFailure(ctx, in, key, scope, err, turnID)
		} else if ctx.Err() == nil {
			b.logger.Warn("Feishu restart turn failed", zap.Error(err))
		}
		return
	}
	if silentReason != "" {
		reportSilentCompletion(silentReason)
		completed = true
		outcome = nil
		return
	}
	delivery, releaseDelivery := conversation.FinalDelivery(ctx, savedFinal)
	defer releaseDelivery()
	delivery = context.WithValue(delivery, finalPostReceiptKey{}, true)
	if (claimedShell || restart != nil) && !b.matchesAuthorizedScope(delivery, key, scope) {
		return
	}
	// Some providers can return visible commentary before the accepted
	// final segment. Strip control lines there without staging any files.
	reply = stripArtifactDirectives(reply)
	if restart != nil && b.timerPost != nil {
		tracker.SetPhase(busyturn.Send)
		sendText := func(request context.Context, content string) error {
			if !queueTurn.owns(request, scope) || !b.matchesAuthorizedScope(request, key, scope) {
				return errArtifactRejected
			}
			return b.timerPost(request, scope.ChatID, "restart:"+turnID, content)
		}
		if attachments != nil && len(attachments.files) != 0 && savedFinal && artifactCurrent(delivery) {
			finish()
			sender := b
			sender.reply = func(request context.Context, _ incoming, content string) error { return sendText(request, content) }
			err = sender.deliverArtifacts(delivery, artifactSource, reply, attachments, func() bool { return artifactCurrent(delivery) })
		} else {
			if attachments != nil && len(attachments.files) != 0 {
				reply = appendResumedArtifactHold(reply)
			}
			err = sendText(delivery, richText(reply))
		}
	} else if restart == nil && attachments != nil && len(attachments.files) != 0 {
		finish()
		tracker.SetPhase(busyturn.Send)
		err = b.deliverArtifacts(delivery, in, reply, attachments, func() bool {
			return b.authorizes(scope) && b.matchesAuthorizedScope(delivery, key, scope)
		})
	} else if restart == nil {
		tracker.SetPhase(busyturn.Send)
		err = b.reply(delivery, in, richText(reply))
	} else {
		err = errPostUnconfirmed
	}
	if err != nil {
		outcome = err
		authorized := func(request context.Context) bool {
			return b.matchesAuthorizedScope(request, key, scope) && (restart == nil || queueTurn.owns(request, scope))
		}
		noticeKey := in.id + "\x00turn_error"
		var send func(context.Context, string) error
		if restart == nil && b.notice != nil {
			send = func(request context.Context, post string) error { return b.notice(request, in, post) }
		} else if restart != nil && b.timerPost != nil {
			noticeKey = "restart:" + turnID + "\x00turn_error"
			send = func(request context.Context, post string) error {
				return b.timerPost(request, scope.ChatID, noticeKey, post)
			}
		}
		b.reportReplyDeliveryFailure(delivery, scope.ChatID, noticeKey, turnID, err, authorized, send)
		return
	}
	completed = true
	outcome = nil
	tracing.TurnOutput(ctx, stripArtifactDirectives(finalSegment.Text(reply)))
	b.logger.Info("Feishu reply workflow completed")
}

func (b bot) reactToMessage(ctx context.Context, reactions *sync.WaitGroup, id string) {
	if b.react == nil || ctx.Err() != nil {
		return
	}
	request, cancel := context.WithTimeout(ctx, time.Second)
	reactions.Go(func() {
		defer cancel()
		b.react(request, id)
	})
}

func (b bot) followUpReporter(ctx context.Context, progress *progressHistory, reactions *sync.WaitGroup) func([]string) {
	return func(ids []string) {
		progress.rotate(time.Now())
		for _, id := range ids {
			b.reactToMessage(ctx, reactions, id)
		}
	}
}

func (b bot) turnTools(ctx context.Context, images vision.Storage, silentReason *string) context.Context {
	ctx = tools.WithDoNothing(ctx, func(reason string) { *silentReason = reason })
	if b.loadMemory != nil {
		ctx = conversation.WithWorkspaceMemory(ctx, b.loadMemory)
	}
	if images != nil {
		return tools.WithScopedImageLookup(ctx, images)
	}
	return conversation.WithImageReplayOnly(ctx)
}

func bindTickerManager(ctx context.Context, key conversation.Key, bound conversation.TickerCommandStore) context.Context {
	return tools.WithTickerManager(ctx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
		return cmd.Execute(ctx, bound, key, time.Now())
	})
}

func (b bot) timerTurn(ctx context.Context, wake tickerWake) {
	queueTurn, _ := ctx.(queuedTurnContext)
	ctx = conversation.WithFeishuShellCompletionHistory(servicelog.InheritLogger(conversation.InheritShutdown(turnContext{ctx}, ctx), ctx))
	ctx = model.WithProviderOriginalLimit(ctx, maxArtifactFile)
	scope := wake.mapping.Scope
	tracker := queueTurn.debugTracker()
	tracker.SetPhase(busyturn.Store)
	session, key, release, err := b.bindSession(ctx, scope, true)
	if err != nil {
		if ctx.Err() == nil {
			b.logger.Warn("Feishu timer session unavailable", zap.Error(err))
		}
		return
	}
	defer release()
	if key != wake.mapping.Key {
		return
	}
	bound, err := b.bindTickers(ctx, key, scope)
	if err != nil {
		if ctx.Err() == nil {
			b.logger.Warn("Feishu timer wake could not be opened", zap.Error(err))
		}
		return
	}
	pending, err := bound.HasPendingTickerEvents(ctx, key)
	if err != nil || !pending {
		if err != nil && ctx.Err() == nil {
			b.logger.Warn("Feishu pending timer events unavailable", zap.Error(err))
		}
		return
	}

	completed := false
	var claimedID atomic.Int64
	defer func() {
		if claimedID.Load() > 0 {
			queueTurn.observeShutdown(ctx, &completed)
		}
	}()
	turnID := generatedid.New(generatedid.Turn)
	if queueTurn.recovery != nil {
		queueTurn.recovery.turnID = turnID
	}
	b.logger = b.logger.With(zap.String("turn_id", turnID), zap.String("version", b.telemetry.BuildVersion))
	ctx = withDebugTracker(tracker.Begin(b.telemetry.Recorder.Context(ctx), "", turnID), tracker)
	ctx, turn := tracing.StartTurn(ctx, "feishu.timer", turnID)
	tracker.Trace(ctx)
	var outcome error
	defer func() { turn.End(outcome) }()
	tracker.SetPhase(busyturn.Input)
	workspace := b.imageImportWorkspace(scope)
	images, imageErr := b.turnImages(ctx, key, scope, workspace != "")
	b.warnImageReplay(imageErr)
	var attachments *artifactTurn
	if b.artifactAPI != nil && workspace != "" {
		dataRoot, _ := b.scoped.FeishuDataRoot(ctx)
		attachments = newArtifactTurn(workspace, dataRoot, scope, incoming{})
	}
	var originalAttachmentTurn *artifactTurn
	var originalAttachmentSource incoming
	var originalCurrent func(context.Context) bool
	var refreshOriginal func(context.Context, int64)
	var originalReview *conversation.DeliveryReview
	var savedSources []string
	var evaluated int64
	var silentReason string
	progress := &progressHistory{waitingForClaim: true}
	progressBot := b
	progressBot.cards = b.timerProgressCards(wake.mapping, turnID)
	modelCtx, reportSilentCompletion, finishProgress := progressBot.startProgressHistory(ctx, scope.ChatID, "", progress, true)
	// Tool definitions are prepared before dispatch. Side effects require a durable claim.
	bound.claimed = func(id int64, events []conversation.TickerEvent) {
		claimedID.Store(id)
		progress.appendTickers(time.Now(), events)
	}
	var questionDelivered bool
	modelCtx = b.withTimerQuestion(modelCtx, wake.mapping, claimedID.Load, &questionDelivered)
	modelCtx = tools.WithSkillLoading(modelCtx, b.registry)
	modelCtx = tools.WithFeishuFileTools(modelCtx, b.registry, func(ctx context.Context) bool {
		return claimedID.Load() > 0 && b.matchesAuthorizedScope(ctx, key, scope)
	})
	modelCtx = b.turnTools(modelCtx, images, &silentReason)
	modelCtx = b.bindImageImport(modelCtx, scope, key, images, workspace, func() bool { return claimedID.Load() > 0 })
	modelCtx = bindTickerManager(modelCtx, key, bound)
	modelCtx = b.bindTickerShell(modelCtx, key, scope, claimedID.Load)
	modelCtx = conversation.WithSavedFollowUpTurnObserver(modelCtx, func(id int64) { evaluated = id })
	var reactions sync.WaitGroup
	defer reactions.Wait()
	modelCtx, inputOptions := b.withFollowUpImages(modelCtx, key, scope, &reactions, turnInputOptions{
		reportCompact: func(err error) {
			if err != nil && !errors.Is(err, conversation.ErrRequestPrefixUnchanged) {
				progress.append(time.Now(), "上下文压缩失败，将尝试使用原历史发送本批消息。", false)
			}
		},
		claimed: func() bool { return claimedID.Load() > 0 },
		inspectFile: func(ctx context.Context, in incoming) incoming {
			return b.inspectFileCandidate(ctx, in, key, scope)
		},
		report:            b.followUpReporter(ctx, progress, &reactions),
		reportFileFailure: b.followUpFileFailureReporter(ctx, &reactions),
		observeSavedInput: func(in incoming) {
			if in.id == "" || scopeFor(b.cfg, in) != scope {
				return
			}
			if attachments != nil {
				attachments.observe(in)
			}
			if in.authoredInput().Bounded() != nil {
				savedSources = append(savedSources, in.id)
			}
		},
	})
	modelCtx = queueTurn.withTurnInput(modelCtx, scope, inputOptions)
	savedFinal := false
	modelCtx = conversation.WithSavedFinalObserver(modelCtx, func() { savedFinal = true })
	modelCtx = conversation.WithPreservedReplyWhitespace(modelCtx)
	modelCtx = conversation.WithFinalReplyPartsFilter(modelCtx, func(prefix, text string) string {
		if text == "" {
			prefix, _, _ = originalReview.FilterParts(prefix, "")
			return prefix
		}
		prefix, text, permitted := originalReview.FilterParts(prefix, text)
		if claimedID.Load() == 0 || !permitted {
			return prefix + stripArtifactDirectives(text)
		}
		if refreshOriginal != nil {
			if len(savedSources) != 0 {
				refreshOriginal(modelCtx, evaluated)
			}
			if originalAttachmentTurn == nil {
				return prefix + stripArtifactDirectives(text)
			}
			return prefix + originalAttachmentTurn.filter(text)
		}
		if attachments == nil || !attachments.direct {
			return prefix + stripArtifactDirectives(text)
		}
		return prefix + attachments.filter(text)
	})
	prepare := bound.PrepareTickerTurnForDelivery(bound.claimed, func(ctx context.Context, origin, generation int64) (string, func(int64)) {
		task := conversation.ShellJobScope{Key: key, Generation: generation}
		suffix := "\x00ticker\x00" + turnID
		owns := func(request context.Context) bool { return queueTurn.owns(request, scope) }
		var review *conversation.DeliveryReview
		turn, source, inputs, current := b.resumedArtifacts(ctx, wake.mapping, task, origin, suffix, queueTurn, owns, &review)
		if turn == nil {
			return "", nil
		}
		return review.Evidence(inputs), func(id int64) {
			originalReview = review
			originalAttachmentTurn, originalAttachmentSource, originalCurrent = turn, source, current
			refreshOriginal = func(ctx context.Context, evaluated int64) {
				if evaluated != id {
					originalAttachmentTurn = nil
					return
				}
				originalAttachmentTurn, originalAttachmentSource, _, originalCurrent = b.resumedArtifactsReviewed(ctx,
					wake.mapping, task, origin, suffix, queueTurn, owns, evaluated, savedSources, nil, originalReview)
			}
		}
	})
	reply, id, err := session.ReplyToTicker(modelCtx, prepare)
	if err == nil && silentReason != "" {
		reportSilentCompletion(silentReason)
	}
	finish := func(deliverFinal func()) {
		receipt := finishProgress(deliverFinal)
		if claimedID.Load() > 0 && queueTurn.recovery != nil && receipt.MessageID != "" {
			queueTurn.recovery.progress = receipt
		}
	}
	if questionDelivered {
		finish(nil)
		completed = err == nil
		outcome = err
		if err != nil {
			b.logger.Warn("Feishu timer question delivered but turn did not finish")
		}
		return
	}
	if err != nil {
		outcome = err
		if conversation.IsTickerModelFailure(err) {
			report := func() { b.reportTimerFailure(ctx, wake.mapping, id, err, turnID) }
			if b.timerPost != nil && !errors.Is(err, context.Canceled) && turnprogress.CanDeliverTurn(ctx, err) {
				finish(report)
			} else {
				finish(nil)
				report() // retain the diagnostic log even when no notice can be sent
			}
			return
		}
		finish(nil)
		if id != 0 {
			b.logger.Warn("Feishu timer turn interrupted after durable dispatch intent")
		} else if ctx.Err() == nil && !errors.Is(err, conversation.ErrTickerNoEvents) {
			b.logger.Warn("Feishu timer turn failed before dispatch")
		}
		return
	}
	if silentReason != "" || b.timerPost == nil {
		finish(nil)
		completed = silentReason != ""
		return
	}
	finish(func() {
		delivery, releaseDelivery := conversation.FinalDelivery(ctx, savedFinal)
		defer releaseDelivery()
		delivery = context.WithValue(delivery, finalPostReceiptKey{}, true)
		if delivery.Err() != nil {
			return
		}
		// The persisted turn ID and exact owner identify this post independently of
		// inbound message IDs. A send with an uncertain outcome is never retried.
		if _, err := b.bindTickers(delivery, key, scope); err != nil {
			outcome = err
			return
		}
		tracker.SetPhase(busyturn.Send)
		postKey := tickerPostKey(wake.mapping, id)
		reply = stripArtifactDirectives(reply)
		target := incoming{chat: scope.ChatID, replyUUIDSuffix: postKey, artifactTimerTurnID: id, group: scope.ChatKind == "group"}
		authorize := func() bool { return delivery.Err() == nil && b.matchesAuthorizedScope(delivery, key, scope) }
		if refreshOriginal != nil {
			attachments = originalAttachmentTurn
		}
		if originalAttachmentTurn != nil {
			target = originalAttachmentSource
			target.artifactTimerTurnID = id
			authorize = func() bool { return originalCurrent(delivery) }
			if len(attachments.files) != 0 && (!savedFinal || !authorize()) {
				reply = appendResumedArtifactHold(reply)
				attachments = nil
			}
		}
		if attachments != nil && len(attachments.files) != 0 && savedFinal && id > 0 && claimedID.Load() == id {
			// No reply to a guessed inbound message: both content and uploads
			// are routed by the claimed timer's original scope.
			sender := b
			sender.reply = func(ctx context.Context, _ incoming, content string) error {
				return b.timerPost(ctx, scope.ChatID, postKey, content)
			}
			outcome = sender.deliverArtifacts(delivery, target, reply, attachments, authorize)
		} else {
			outcome = b.timerPost(delivery, scope.ChatID, postKey, richText(reply))
		}
		completed = outcome == nil
		if outcome != nil {
			noticeKey := postKey + "\x00turn_error"
			b.reportReplyDeliveryFailure(delivery, scope.ChatID, noticeKey, turnID, outcome,
				func(request context.Context) bool {
					return id > 0 && claimedID.Load() == id && b.matchesAuthorizedScope(request, key, scope)
				},
				func(request context.Context, post string) error {
					return b.timerPost(request, scope.ChatID, noticeKey, post)
				})
		}
	})
}

func tickerPostKey(mapping feishuMapping, id int64) string {
	scope := mapping.Scope
	return strings.Join([]string{"timer", scope.AppID, scope.UserOpenID, scope.ChatKind, scope.ChatID,
		strconv.Itoa(mapping.Key.ThreadID), strconv.FormatInt(id, 10)}, "\x00")
}

func scopeFor(cfg config.Feishu, in incoming) feishuScope {
	kind := "p2p"
	if in.group {
		kind = "group"
	}
	return feishuScope{AppID: cfg.AppID, UserOpenID: cfg.UserOpenID, ChatID: in.chat, ChatKind: kind}
}

// Telemetry supplies startup-owned tracing, diagnostics and model menu services.
type Telemetry struct {
	Recorder     *tracing.Recorder
	BuildVersion string
	ModelMenus   chatcommands.ModelSource
}

// RunScoped serves Feishu using the caller-owned shared conversation store.
func RunScoped(ctx context.Context, cfg config.Feishu, storage *sqlite.Channels, model conversation.Model, logger *zap.Logger, load func(context.Context) string, registry *tools.Registry, telemetry Telemetry) error {
	if storage == nil {
		return errors.New("missing Feishu conversation storage")
	}

	if err := cfg.Validate(); err != nil {
		return err
	}
	files := newFileIngress(cfg, lark.FeishuBaseUrl, newImageBoundHTTPClient(nil))
	api := files.api
	notices := newAccessNotices(ctx, api, logger)
	defer notices.close()
	post := func(ctx context.Context, chat, id, content string) error {
		return createPost(ctx, api, chat, id, content)
	}
	questions := newQuestions(cfg, questionSender(api), func(ctx context.Context, id, content string) error {
		return updateCard(ctx, api, id, content)
	}, logger)
	questions.sendDirect = directQuestionSender(api)
	b := bot{cfg: cfg, notices: notices, storage: storage, model: model, logger: logger, loadMemory: load, telemetry: telemetry,
		images: &imageIngress{api: api, slots: make(chan struct{}, 1)}, registry: registry, cards: newProgressCards(api),
		questions: questions, files: files, artifactAPI: api,
		react: func(ctx context.Context, sourceID string) {
			sendStartReaction(ctx, api, sourceID)
		},
		reply: func(ctx context.Context, in incoming, content string) error {
			return sendPost(ctx, api, in, content)
		},
		timerPost: post,
		shellPost: post,
		notice: func(ctx context.Context, in incoming, content string) error {
			return sendNoticePost(ctx, api, in, content)
		}}
	if registry != nil && registry.Workspace() != "" {
		b.scopedJobs = new(sqlite.ChannelJobs)
		b.scopedShells = tools.NewScopedBackgroundShells(ctx, b.scopedJobs, nil, true, registry.Workspace(), logger, nil)
		defer b.scopedShells.Close()
	}
	b.menus = newCommandMenus(cfg, func(ctx context.Context, in incoming, id, content string) (string, error) {
		return sendCard(ctx, api, in.id, in.chat, id, content)
	})
	work, _, observeStop, closeService := conversation.ServiceShutdown(ctx)
	defer closeService()
	q, closeInbox := b.startInboxWithIntake(work, ctx, observeStop)
	ready := make(chan struct{})
	restored := make(chan struct{})
	q.restoreReady = restored
	var readyOnce sync.Once
	restartCtx, stopRestart := context.WithCancel(ctx)
	restartDone := make(chan struct{})
	go func() {
		defer close(restartDone)
		select {
		case <-restartCtx.Done():
			close(restored)
		case <-ready:
			if err := b.restorePendingInputs(restartCtx, q); err != nil && restartCtx.Err() == nil {
				logger.Warn("Load Feishu pending inputs failed", zap.Error(err))
			}
			close(restored)
			b.loadRestartWork(restartCtx, q)
		}
	}()
	defer func() {
		observeStop()
		stopRestart()
		<-restartDone
		if !conversation.IsShutdown(work) {
			closeService()
		}
		closeInbox()
	}()
	handler := dispatcher.NewEventDispatcher("", "")
	handler.InitConfig(larkevent.WithLogger(quietSDK{}))
	handler.OnP2MessageReceiveV1(b.receiver(q))
	handler.OnP2CardActionTrigger(b.cardCallback(q))
	registerIgnoredNotifications(handler, logger)
	ws := larkws.NewClient(cfg.AppID, cfg.AppSecret, larkws.WithDomain(lark.FeishuBaseUrl),
		larkws.WithLogger(callbackSDKLogger{logger: logger}), larkws.WithEventHandler(handler),
		larkws.WithOnReady(func() {
			storage.RegisterConnection("feishu", cfg.AppID, cfg.UserOpenID, b.authorizeIdentity)
			logger.Info("Feishu connection ready")
			readyOnce.Do(func() { close(ready) })
		}),
		larkws.WithOnReconnecting(func() { logger.Warn("Feishu connection reconnecting") }))
	if err := ws.Start(ctx); err != nil && ctx.Err() == nil {
		return errors.New("the Feishu long connection stopped")
	}
	return nil
}

func (b bot) startInbox(ctx context.Context) (*inbox, func()) {
	return b.startInboxWithIntake(ctx, ctx, nil)
}

func (b bot) startInboxWithIntake(ctx, intake context.Context, observeStop func()) (*inbox, func()) {
	q := newInbox(ctx, b.cfg, b.turn)
	q.intake, q.observeStop = intake, observeStop
	if b.storage != nil {
		q.restartBot = &b
		if b.files != nil {
			q.fetchFile = b.fetchDownload
			q.downloads = make(map[feishuScope]*inboundfiles.Scope)
		}
		q.journal = func(scope feishuScope) sqlite.PendingInbox {
			return b.storage.PendingInbox(feishuIdentity(scope), b.authorizeIdentity)
		}
	}
	q.questions = b.questions
	q.debug = b.debugCommand
	q.control = b.turn
	q.handleTimer = b.timerTurn
	if b.shellPost != nil {
		q.handleShell = b.shellCompletionTurn
	}
	source := b.scopedTickerSource(q.tryAdmitTimer, q.tryAdmitShellCompletion)
	unregister, registered := timers.Register(intake, source)
	if !registered {
		standalone, stop := timers.WithScheduler(intake, time.Now(), b.logger)
		unregister, _ = timers.Register(standalone, source)
		return q, func() { unregister(); stop(); q.close() }
	}
	return q, func() { unregister(); q.close() }
}

func sendStartReaction(ctx context.Context, api *lark.Client, sourceID string) {
	emoji := larkim.NewEmojiBuilder().EmojiType("StatusFlashOfInspiration").Build()
	body := larkim.NewCreateMessageReactionReqBodyBuilder().ReactionType(emoji).Build()
	req := larkim.NewCreateMessageReactionReqBuilder().MessageId(sourceID).Body(body).Build()
	_, _ = api.Im.MessageReaction.Create(ctx, req)
}

func sendPost(ctx context.Context, api *lark.Client, in incoming, content string) error {
	// Preserve the final reply UUID derived from the original message ID.
	return createPost(ctx, api, in.chat, in.id+in.replyUUIDSuffix, content)
}

func sendNoticePost(ctx context.Context, api *lark.Client, in incoming, content string) error {
	return createPost(ctx, api, in.chat, in.id+"\x00turn_error", content)
}

func createPost(ctx context.Context, api *lark.Client, chat, uuidKey, content string) error {
	digest := sha256.Sum256([]byte(uuidKey))
	fields := []zap.Field{zap.String("chat_id", chat), zap.String("request_uuid", hex.EncodeToString(digest[:16]))}
	servicelog.Debug(ctx, "Feishu post delivery", append(fields, zap.String("outcome", "attempted"))...)
	var response finalPostResponse
	request := context.WithValue(ctx, finalPostResponseKey{}, &response)
	resp, cause := requestMessage(request, api, chat, uuidKey, "post", content)
	strict := ctx.Value(finalPostReceiptKey{}) != nil
	id, actualChat, reason, err := checkPostReceipt(resp, cause, &response, chat, strict)
	outcome := "acknowledged"
	if failure, ok := errors.AsType[*turnprogress.ReplyDeliveryError](err); ok {
		outcome = failure.Outcome
	}
	status, _, _ := response.Result()
	if resp != nil && resp.ApiResp != nil {
		status = resp.StatusCode
		fields = append(fields, zap.Int("platform_code", resp.Code))
	}
	servicelog.Debug(ctx, "Feishu post delivery", append(fields, zap.String("outcome", outcome), zap.String("reason", reason),
		zap.Int("http_status", status), zap.String("message_id", id), zap.String("receipt_chat_id", actualChat))...)

	if jobID, ok := strings.CutPrefix(uuidKey, shellCompletionPostPrefix); ok {
		fields := []zap.Field{zap.String("job_id", jobID), zap.String("chat_id", chat), zap.Error(err),
			zap.String("message_id", id), zap.String("receipt_chat_id", actualChat)}
		if reason != "" {
			servicelog.Debug(ctx, "shell completion delivery unconfirmed", append(fields, zap.String("reason", reason))...)
		} else {
			servicelog.Debug(ctx, "shell completion delivery acknowledged", fields...)
		}
	}
	// Non-answer posts retain their existing caller contract. In particular,
	// startup shell and notice paths have their own receipt handling.
	if !strict && cause == nil && resp != nil && resp.ApiResp != nil &&
		resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Success() && id != "" {
		return nil
	}
	return err
}

func requestMessage(ctx context.Context, api *lark.Client, chat, uuidKey, msgType, content string) (*larkim.CreateMessageResp, error) {
	body := createMessageBody(chat, uuidKey, msgType, content)
	req := larkim.NewCreateMessageReqBuilder().ReceiveIdType("chat_id").Body(body).Build()
	return api.Im.Message.Create(ctx, req)
}

func createMessageBody(chat, uuidKey, msgType, content string) *larkim.CreateMessageReqBody {
	digest := sha256.Sum256([]byte(uuidKey))
	return larkim.NewCreateMessageReqBodyBuilder().ReceiveId(chat).MsgType(msgType).Content(content).
		Uuid(hex.EncodeToString(digest[:16])).Build()
}

func createMessage(ctx context.Context, api *lark.Client, chat, uuidKey, msgType, content string) (string, string, error) {
	resp, err := requestMessage(ctx, api, chat, uuidKey, msgType, content)
	// Require a positive receipt. An error response cannot establish that
	// the answer was never delivered.
	if err != nil || resp == nil || resp.ApiResp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 ||
		!resp.Success() || resp.Data == nil || value(resp.Data.MessageId) == "" {
		return "", "", errPostUnconfirmed
	}
	return value(resp.Data.MessageId), value(resp.Data.ChatId), nil
}

func sendReply(ctx context.Context, api *lark.Client, sourceID, msgType, uuidKey, content string) (*larkim.ReplyMessageResp, error) {
	digest := sha256.Sum256([]byte(uuidKey))
	body := larkim.NewReplyMessageReqBodyBuilder().MsgType(msgType).Content(content).
		ReplyInThread(false).Uuid(hex.EncodeToString(digest[:16])).Build()
	req := larkim.NewReplyMessageReqBuilder().MessageId(sourceID).Body(body).Build()
	resp, err := api.Im.Message.Reply(ctx, req)
	if err != nil || resp == nil || !resp.Success() {
		return nil, errors.New("the Feishu message reply failed")
	}
	return resp, nil
}

// SDK diagnostics can include remote errors or request details.
type quietSDK struct{}

func (quietSDK) Debug(context.Context, ...any) {}
func (quietSDK) Info(context.Context, ...any)  {}
func (quietSDK) Warn(context.Context, ...any)  {}
func (quietSDK) Error(context.Context, ...any) {}

var _ larkcore.Logger = quietSDK{}
