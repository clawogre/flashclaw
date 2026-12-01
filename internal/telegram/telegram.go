package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

const (
	maxTopics    = 32
	topicQueue   = 8
	maxFollowUps = 8
	dedupeWindow = 256
	sendTimeout  = 12 * time.Second
)

type incoming struct {
	messageID       int
	text            string
	directText      bool
	attachment      *attachment
	command         contextCommand
	callback        *questionCallback
	replyTo         questionTarget
	questionContext string
	ticker          *tickerNotice
	completion      *shellCompletionNotice
	indirect        bool
}

func (item incoming) isQuestionInteraction(active *pendingQuestion) bool {
	return item.callback != nil || item.replyTo.marked || item.replyTo.matches(active)
}

func (item incoming) blocksFollowUps(active *pendingQuestion) bool {
	return item.attachment != nil || item.command != "" || item.isQuestionInteraction(active)
}

type updateIdentity struct {
	updateID   int64
	callbackID string
}

type topicWorker struct {
	queue       *topicInbox
	tickers     *topicTickers
	completions *topicShellCompletions
}

type backgroundShellsKey struct{}

func backgroundShellsIn(ctx context.Context) *tools.BackgroundShells {
	shells, _ := ctx.Value(backgroundShellsKey{}).(*tools.BackgroundShells)
	return shells
}

// Run uses one polling handler to enqueue updates in order. Workers reply in
// order within a topic; a slow topic doesn't block other topic workers.
func Run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace string) error {
	return run(ctx, token, chatID, userID, model, history, logger, workspace)
}

func run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace string, opts ...bot.Option) error {
	ctx, stop := context.WithCancel(ctx)
	ctx = withMessagePacer(ctx, chatID < 0)
	// Telegram embeds the bot token in request URLs. Never follow redirects.
	httpClient := &http.Client{
		Timeout:       55 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	media := newMediaTransport(workspace, httpClient)
	var b *bot.Bot
	var shells *tools.BackgroundShells
	var workers sync.WaitGroup
	defer func() {
		stop()
		if shells != nil {
			shells.Close()
		}
		workers.Wait()
	}()
	var topicsMu sync.Mutex
	topics := make(map[conversation.Key]*topicWorker)
	tickerStore, _ := history.(conversation.TickerStore)
	completionStore, _ := history.(conversation.ShellCompletionStore)
	issued := new(questionMessages)
	topic := func(b *bot.Bot, k conversation.Key, create bool) *topicWorker {
		topicsMu.Lock()
		defer topicsMu.Unlock()
		if worker := topics[k]; worker != nil || !create || ctx.Err() != nil {
			return worker
		}
		if len(topics) >= maxTopics {
			logger.Warn("topic limit reached; update skipped")
			return nil
		}
		worker := &topicWorker{queue: newTopicInbox()}
		topicCtx := ctx
		if tickerStore != nil {
			topicCtx = withTopicTickers(ctx, tickerStore, k, time.Now)
			worker.tickers = tickersIn(topicCtx)
		}
		if completionStore != nil {
			topicCtx = withTopicShellCompletions(topicCtx, completionStore, k)
			worker.completions = shellCompletionsIn(topicCtx)
		}
		topics[k] = worker
		workers.Go(func() { serve(topicCtx, b, k, worker.queue, model, history, logger, media, issued) })
		return worker
	}
	wakeShellTopic := func(k conversation.Key) {
		if worker := topic(b, k, true); worker != nil && worker.completions != nil {
			worker.completions.signal()
		}
	}
	if store, ok := history.(conversation.ShellJobStore); ok {
		var err error
		shells, err = tools.NewBackgroundShells(ctx, store, chatID, workspace, logger, wakeShellTopic)
		if err != nil {
			return err
		}
		ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)
	}
	ackSlots := make(chan struct{}, maxCallbackAcks)
	recent := make(map[int64]struct{})
	recentCallbacks := make(map[string]struct{})
	var ids [dedupeWindow]updateIdentity
	nextID := 0
	enqueue := func(b *bot.Bot, k conversation.Key, item incoming, id updateIdentity) {
		if ctx.Err() != nil {
			return
		}
		if _, seen := recent[id.updateID]; seen {
			return
		}
		if _, seen := recentCallbacks[id.callbackID]; seen {
			return
		}
		// There is no live question in a topic without a worker.
		worker := topic(b, k, item.callback == nil && (!item.replyTo.marked || item.command != ""))
		if worker == nil {
			return
		}
		if worker.tickers != nil {
			worker.tickers.display.noteMessage(item.messageID)
		}
		if !worker.queue.enqueue(item) {
			logger.Warn("topic queue full; update skipped")
			return
		}
		delete(recent, ids[nextID].updateID)
		delete(recentCallbacks, ids[nextID].callbackID)
		ids[nextID] = id
		recent[id.updateID] = struct{}{}
		if id.callbackID != "" {
			recentCallbacks[id.callbackID] = struct{}{}
		}
		nextID = (nextID + 1) % dedupeWindow
	}
	enqueueMessage := func(b *bot.Bot, u *models.Update, command contextCommand) {
		if k, item, ok := route(u.Message, chatID, userID, b.ID(), command, issued); ok {
			enqueue(b, k, item, updateIdentity{updateID: u.ID})
		} else if m := u.Message; m != nil && m.Chat.ID == chatID && m.From != nil && !m.From.IsBot {
			// Even a visible message that does not enter inference can make
			// a previous progress message in this topic stale.
			if worker := topic(b, messageKey(m), false); worker != nil && worker.tickers != nil {
				worker.tickers.display.noteMessage(m.ID)
			}
		}
	}
	handleUpdate := func(_ context.Context, b *bot.Bot, u *models.Update) {
		q := u.CallbackQuery
		if q == nil {
			enqueueMessage(b, u, "")
			return
		}
		if q.ID == "" || len(q.ID) > 256 || ctx.Err() != nil {
			return
		}
		// A topic may be busy with inference. Acknowledge independently with
		// bounded concurrency and leave all question state to the topic worker.
		select {
		case ackSlots <- struct{}{}:
			id := q.ID
			workers.Go(func() {
				defer func() { <-ackSlots }()
				answerQuestionCallback(ctx, b, id, logger)
			})
		default:
			logger.Warn("Telegram callback acknowledgment limit reached")
		}
		if k, click, ok := routeQuestionCallback(q, chatID, userID); ok {
			enqueue(b, k, incoming{callback: &click}, updateIdentity{updateID: u.ID, callbackID: q.ID})
		}
	}
	opts = append([]bot.Option{bot.WithHTTPClient(50*time.Second, mediaAPIClient{httpClient})}, opts...)
	opts = append(opts, bot.WithWorkers(1), bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query"}),
		bot.WithDefaultHandler(handleUpdate),
		bot.WithErrorsHandler(func(err error) {
			// The upstream error can contain request URLs (including the bot token)
			// or raw update bodies. Never log it verbatim.
			if ctx.Err() == nil {
				noteTelegramThrottle(ctx, err)
				logger.Warn("Telegram polling failed", zap.String("error_type", fmt.Sprintf("%T", err)))
			}
		}))
	b, err := bot.New(token, opts...)
	if err != nil {
		return errors.New("Telegram getMe failed; check the test bot token and connectivity")
	}
	registerContextCommands(b, enqueueMessage)
	setContextCommandMenu(ctx, b, chatID, userID, logger)
	if completionStore != nil {
		startup, cancel := context.WithTimeout(ctx, sendTimeout)
		threads, err := completionStore.PendingShellCompletionTopics(startup, chatID, maxTopics)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("recover pending shell completions: %w", err)
		}
		for _, thread := range threads {
			wakeShellTopic(conversation.Key{ChatID: chatID, ThreadID: thread})
		}
	}
	if tickerStore != nil {
		lookup := func(thread int) *topicTickers {
			if worker := topic(b, conversation.Key{ChatID: chatID, ThreadID: thread}, true); worker != nil {
				return worker.tickers
			}
			return nil
		}
		resumeAt := time.Now()
		if err := resumeTickers(ctx, tickerStore, chatID, resumeAt, lookup); err == nil {
			resumeAt = time.Time{}
		} else if ctx.Err() == nil {
			logger.Warn("session timer recovery will retry", zap.Error(err))
		}
		workers.Go(func() { runTickers(ctx, tickerStore, chatID, resumeAt, lookup, logger) })
	}
	logger.Info("FlashClaw polling started")
	b.Start(ctx)
	return nil
}

func route(m *models.Message, chatID, userID, botID int64, command contextCommand, issued *questionMessages) (conversation.Key, incoming, bool) {
	if m == nil || m.Chat.ID != chatID || m.From == nil || m.From.ID != userID || m.From.IsBot || m.SenderChat != nil || m.ID <= 0 {
		return conversation.Key{}, incoming{}, false
	}
	text := strings.TrimSpace(m.Text)
	a := messageAttachment(m)
	item := incoming{messageID: m.ID, text: text, attachment: a, replyTo: questionReplyTarget(m, botID, issued)}
	item.indirect = m.ForwardOrigin != nil || m.ViaBot != nil
	if command == commandTicker && a == nil {
		args, ok := tickerArguments(m)
		if !ok {
			return conversation.Key{}, incoming{}, false
		}
		item.command, item.text = command, args
	} else if command != "" && a == nil && standaloneCommand(m) {
		item.command, item.text = command, ""
	} else if a == nil && (text == "" || strings.HasPrefix(text, "/") && !item.replyTo.marked) {
		return conversation.Key{}, incoming{}, false
	}
	item.directText = item.command == "" && a == nil && text != "" && m.Quote == nil &&
		m.ForwardOrigin == nil && !m.IsAutomaticForward && m.ViaBot == nil && m.SenderBusinessBot == nil && !m.IsFromOffline &&
		!slices.ContainsFunc(m.Entities, func(e models.MessageEntity) bool {
			switch e.Type {
			case models.MessageEntityTypeBlockquote, models.MessageEntityTypeExpandableBlockquote, models.MessageEntityTypePre:
				return true
			}
			return false
		})
	return messageKey(m), item, true
}

func messageKey(m *models.Message) conversation.Key {
	// Omit message_thread_id in General and non-topic chats.
	k := conversation.Key{ChatID: m.Chat.ID}
	if m.IsTopicMessage && m.MessageThreadID > 1 {
		k.ThreadID = m.MessageThreadID
	}
	return k
}

func serve(ctx context.Context, b *bot.Bot, k conversation.Key, queue *topicInbox, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, media *mediaTransport, issued *questionMessages) {
	session := conversation.New(model, history, k)
	var active *pendingQuestion
	tickers := tickersIn(ctx)
	completions := shellCompletionsIn(ctx)
	if tickers != nil {
		announceCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			tickers.runAnnouncements(announceCtx, logger)
		}()
		defer func() { cancel(); <-done }()
	}
	preferUser, preferShell := false, false
	for ctx.Err() == nil {
		item, ok := nextTopicItem(ctx, queue, preferUser, preferShell, logger)
		if !ok {
			return
		}
		if tickers != nil {
			tickers.display.noteMessage(item.messageID)
		}
		if item.command != "" {
			if item.command == commandTicker {
				serveTickerCommand(ctx, b, k, item.text, tickers, logger)
			} else if serveContextCommand(ctx, b, k, session, item.command, logger) {
				active = nil
				if tickers != nil {
					tickers.reset()
				}
			}
			continue
		}
		if item.isQuestionInteraction(active) {
			if item.callback != nil {
				item.text = active.click(ctx, b, *item.callback, logger)
			} else if !item.replyTo.matches(active) || item.attachment != nil {
				continue
			}
			if item.text == "" {
				continue
			}
			answered := active
			active = nil
			item.questionContext = answered.text
			answered.editKeyboard(ctx, b, models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}, logger)
		}
		if item.completion != nil {
			serveShellCompletion(ctx, b, session, queue, item.completion, logger)
			preferShell = false
		} else if sent := serveTurn(ctx, b, k, session, queue, item, logger, media, active); sent != nil {
			active = sent
			issued.remember(sent.messageID)
		}
		// Alternate queued user work with automatic turns, and give the other
		// event source priority when both have a backlog.
		preferUser = item.ticker != nil || item.completion != nil
		if item.ticker != nil {
			preferShell = true
		}
		if tickers != nil {
			// Check SQLite at handoff even when the scheduler has committed
			// an event but its wakeup has not reached this worker yet.
			tickers.signal()
		}
		if completions != nil {
			completions.signal()
		}
	}
}

func serveTurn(ctx context.Context, b *bot.Bot, k conversation.Key, session *conversation.Session, queue *topicInbox, item incoming, logger *zap.Logger, media *mediaTransport, active *pendingQuestion) *pendingQuestion {
	allowTyping := item.messageID == 0 || markReceived(ctx, b, k, item.messageID)
	if ctx.Err() != nil {
		return nil
	}
	turnID := rand.Text()
	turnLogger := logger.With(zap.String("turn_id", turnID))
	ctx, turn := tracing.StartTurn(ctx, "telegram.turn", turnID)
	var err error
	defer func() { turn.End(err) }()
	turnCtx, cancel := context.WithCancel(ctx)
	var typingDone chan struct{}
	if allowTyping {
		typingDone = make(chan struct{})
		go func() {
			defer close(typingDone)
			keepTyping(turnCtx, b, k, typingRefresh)
		}()
	}
	progressCtx, stopProgress := context.WithCancel(ctx)
	progress := startTurnProgress(progressCtx, b, k)
	modelCtx := conversation.WithReasoningSummarySink(turnCtx, func(text string) {
		progress.reportSummary(text)
	})
	modelCtx = conversation.WithToolRoundTextSink(modelCtx, func(text string) {
		progress.reportToolRoundText(text)
	})
	modelCtx = tools.WithActivitySink(modelCtx, func(name, detail string) {
		progress.reportActivity(name, detail)
	})
	modelCtx = conversation.WithCompactionObserver(modelCtx, progress.reportCompaction)
	tickers := tickersIn(ctx)
	var handled []*tickerNotice
	silent := false
	accepted := 0
	canAttach := false
	var retired sync.WaitGroup
	var allowShellStart atomic.Bool
	onLiveEvent := func() {
		allowShellStart.Store(false)
		canAttach = false
	}
	if item.ticker != nil {
		tickers.start(item.ticker)
		handled = append(handled, item.ticker)
		item.text = conversation.TickerInput([]conversation.TickerEvent{item.ticker.event})
		modelCtx = tools.WithTickerCompletion(modelCtx, func() { silent = true })
	} else {
		text, quoted := quoteEventInput(item.text)
		item.text = text
		canManage := !quoted && item.attachment == nil
		canAttach = item.directText && !quoted
		allowShellStart.Store(canManage && !item.indirect && item.callback == nil)
		modelCtx = conversation.WithFollowUpSource(modelCtx, func() ([]string, error) {
			batch, indirect, direct := queue.drainFollowUps(maxFollowUps-accepted, active)
			accepted += len(batch)
			canAttach = canAttach && direct
			for i, text := range batch {
				protected, quoted := quoteEventInput(text)
				batch[i] = protected
				canManage = canManage && !quoted
				canAttach = canAttach && !quoted
			}
			if indirect || !canManage {
				allowShellStart.Store(false)
			}
			return batch, nil
		})
		modelCtx = conversation.WithFollowUpObserver(modelCtx, func() {
			// Finalize the old segment asynchronously. The next segment can
			// collect progress immediately and publishes after the prior segment.
			old, done := progress.finish, make(chan struct{})
			retired.Go(func() {
				defer close(done)
				old().log(turnLogger)
			})
			progress = startProgressSegment(progressCtx, b, k, done, "↪️ 已接入补充")
		})
		if tickers != nil && canManage {
			modelCtx = tools.WithTickerManager(modelCtx, func(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
				if !canManage {
					return conversation.TickerResult{}, errors.New("timer management requires direct Telegram user input")
				}
				return tickers.manage(ctx, cmd)
			})
		}
	}
	if tickers != nil {
		modelCtx = conversation.WithTickerSource(modelCtx, func(limit int) ([]conversation.TickerEvent, error) {
			notices, err := tickers.take(turnCtx, limit)
			if len(notices) != 0 {
				// Providers build the tool set before taking ticker input.
				// The start_shell handler checks this flag on each call.
				onLiveEvent()
			}
			events := make([]conversation.TickerEvent, 0, len(notices))
			for _, notice := range notices {
				events = append(events, notice.event)
			}
			if item.ticker != nil {
				handled = append(handled, notices...)
			}
			return events, err
		})
	}
	var reply finalReply
	modelCtx = conversation.WithFinalReplyFilter(modelCtx, func(text string) string {
		// This gate tracks origin only. The model judges whether the current
		// direct user text explicitly requests these files.
		if canAttach {
			return reply.prepareAttachments(text, media)
		}
		return reply.prepareAttachments(text, nil)
	})
	if item.attachment != nil {
		item.text, err = media.receive(turnCtx, b, item.attachment)
		item.text, _ = quoteEventInput(item.text)
	}
	if err == nil {
		if shells := backgroundShellsIn(ctx); shells != nil {
			if scope, ok := shells.Scope(turnCtx, k); ok {
				modelCtx = shells.WithTools(modelCtx, scope, allowShellStart.Load)
				modelCtx = shellCompletionsIn(ctx).withSource(modelCtx, queue, scope, onLiveEvent)
			}
		}
		modelCtx = tools.WithTelegramWait(modelCtx, func(ctx context.Context) tools.WaitReason {
			return queue.waitFor(ctx, tickers, item.ticker == nil && accepted < maxFollowUps, active, turnLogger)
		})
		modelCtx = tools.WithTelegramQuestion(modelCtx, func(spec tools.TelegramQuestion) string {
			reply.question = newPendingQuestion(k, spec)
			return reply.question.text
		})
		reply.text, err = session.Reply(conversation.WithReplyTarget(modelCtx, item.questionContext), item.text)
	}
	if silent && err == nil {
		tickers.complete(handled)
	}
	cancel()
	if typingDone != nil {
		<-typingDone
	}
	progress.finish().log(turnLogger)
	stopProgress()
	retired.Wait()
	if silent && err == nil {
		return nil
	}
	if deliverTurn(ctx, b, k, "answer", reply, err, turnLogger) && err == nil {
		return reply.question
	}
	return nil
}

func deliverTurn(ctx context.Context, b *bot.Bot, k conversation.Key, deliveryKind string, reply finalReply, err error, turnLogger *zap.Logger) bool {
	if ctx.Err() != nil {
		return false
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	sendStarted := time.Now()
	var notice string
	if err != nil {
		deliveryKind = "system_error"
		reason, detail := turnErrorDetails(err)
		turnLogger.Warn("turn failed", turnErrorFields(err, reason)...)
		err = sendTurnError(sendCtx, b, k, detail)
	} else if reply.question != nil {
		deliveryKind = "question"
		err = reply.question.send(sendCtx, b, reply.text)
	} else if deliveryKind == "answer" {
		notice, err = reply.send(sendCtx, b, k, turnLogger)
	} else {
		_, err = sendPlainReply(sendCtx, b, k, reply.text)
	}
	cancel()
	if notice != "" && ctx.Err() == nil {
		// Report uncertain delivery with a new text-only message. Do not
		// replay the final reply or reuse an expired upload context.
		noticeCtx, stop := context.WithTimeout(ctx, sendTimeout)
		_, noticeErr := sendPlainReply(noticeCtx, b, k, notice)
		stop()
		err = errors.Join(err, noticeErr)
	}
	duration := zap.Int64("elapsed_ms", time.Since(sendStarted).Milliseconds())
	if err == nil {
		turnLogger.Info("Telegram reply acknowledged", zap.String("kind", deliveryKind), duration)
	} else if ctx.Err() == nil {
		turnLogger.Warn("Telegram reply failed", zap.String("kind", deliveryKind), duration,
			zap.String("outcome", telegramRequestOutcome(err, false, "")), zap.String("error_type", fmt.Sprintf("%T", err)))
	}
	return err == nil
}
