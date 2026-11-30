package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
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
	attachment      *attachment
	command         contextCommand
	callback        *questionCallback
	replyTo         questionTarget
	questionContext string
}

func (item incoming) isQuestionInteraction(active *pendingQuestion) bool {
	return item.callback != nil || item.replyTo.marked || item.replyTo.matches(active)
}

type updateIdentity struct {
	updateID   int64
	callbackID string
}

// Run uses one polling handler to enqueue updates in order. Workers reply in
// order within a topic; a slow topic doesn't block other topic workers.
func Run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace string) error {
	return run(ctx, token, chatID, userID, model, history, logger, workspace)
}

func run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, workspace string, opts ...bot.Option) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ctx = withMessagePacer(ctx, chatID < 0)
	// Telegram embeds the bot token in request URLs. Never follow redirects.
	httpClient := &http.Client{
		Timeout:       55 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	media := newMediaTransport(workspace, httpClient)
	var workers sync.WaitGroup
	topics := make(map[conversation.Key]chan incoming)
	issued := new(questionMessages)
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
		queue := topics[k]
		if queue == nil {
			if item.callback != nil || item.replyTo.marked && item.command == "" {
				return // There is no live question in a topic without a worker.
			}
			if len(topics) >= maxTopics {
				logger.Warn("topic limit reached; message skipped")
				return
			}
			queue = make(chan incoming, topicQueue)
			topics[k] = queue
			workers.Go(func() { serve(ctx, b, k, queue, model, history, logger, media, issued) })
		}
		select {
		case queue <- item:
			delete(recent, ids[nextID].updateID)
			delete(recentCallbacks, ids[nextID].callbackID)
			ids[nextID] = id
			recent[id.updateID] = struct{}{}
			if id.callbackID != "" {
				recentCallbacks[id.callbackID] = struct{}{}
			}
			nextID = (nextID + 1) % dedupeWindow
		default:
			logger.Warn("topic queue full; update skipped")
		}
	}
	enqueueMessage := func(b *bot.Bot, u *models.Update, command contextCommand) {
		if k, item, ok := route(u.Message, chatID, userID, b.ID(), command, issued); ok {
			enqueue(b, k, item, updateIdentity{updateID: u.ID})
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
	logger.Info("FlashClaw polling started")
	b.Start(ctx)
	stop()
	workers.Wait()
	return nil
}

func route(m *models.Message, chatID, userID, botID int64, command contextCommand, issued *questionMessages) (conversation.Key, incoming, bool) {
	if m == nil || m.Chat.ID != chatID || m.From == nil || m.From.ID != userID || m.From.IsBot || m.SenderChat != nil || m.ID <= 0 {
		return conversation.Key{}, incoming{}, false
	}
	text := strings.TrimSpace(m.Text)
	a := messageAttachment(m)
	item := incoming{messageID: m.ID, text: text, attachment: a, replyTo: questionReplyTarget(m, botID, issued)}
	if command != "" && a == nil && standaloneCommand(m) {
		item.command, item.text = command, ""
	} else if a == nil && (text == "" || strings.HasPrefix(text, "/") && !item.replyTo.marked) {
		return conversation.Key{}, incoming{}, false
	}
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

func serve(ctx context.Context, b *bot.Bot, k conversation.Key, queue <-chan incoming, model conversation.Model, history conversation.ContextStore, logger *zap.Logger, media *mediaTransport, issued *questionMessages) {
	session := conversation.New(model, history, k)
	// Hold the first item that needs separate handling ahead of later text.
	pending := make(chan incoming, 1)
	var active *pendingQuestion
	for ctx.Err() == nil {
		next := queue
		if len(pending) != 0 {
			next = pending
		}
		select {
		case <-ctx.Done():
			return
		case item := <-next:
			if item.command != "" {
				if serveContextCommand(ctx, b, k, session, item.command, logger) {
					active = nil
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
			if sent := serveTurn(ctx, b, k, session, queue, pending, item, logger, media, active); sent != nil {
				active = sent
				issued.remember(sent.messageID)
			}
		}
	}
}

func serveTurn(ctx context.Context, b *bot.Bot, k conversation.Key, session *conversation.Session, queue <-chan incoming, pending chan<- incoming, item incoming, logger *zap.Logger, media *mediaTransport, active *pendingQuestion) *pendingQuestion {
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
	reportSummary, reportActivity, reportCompaction, finishProgress := startTurnProgress(progressCtx, b, k)
	modelCtx := tools.WithActivitySink(conversation.WithReasoningSummarySink(turnCtx, func(text string) {
		reportSummary(text)
	}), func(name, detail string) {
		reportActivity(name, detail)
	})
	modelCtx = conversation.WithCompactionObserver(modelCtx, reportCompaction)
	accepted := 0
	var retired sync.WaitGroup
	modelCtx = conversation.WithFollowUpSource(modelCtx, func() ([]string, error) {
		batch := drainFollowUps(queue, maxFollowUps-accepted, pending, active)
		accepted += len(batch)
		return batch, nil
	})
	modelCtx = conversation.WithFollowUpObserver(modelCtx, func() {
		// Finalize the old segment asynchronously. The next segment can
		// collect progress immediately and publishes after the prior segment.
		old, done := finishProgress, make(chan struct{})
		retired.Go(func() {
			defer close(done)
			old().log(turnLogger)
		})
		reportSummary, reportActivity, _, finishProgress = startProgressSegment(progressCtx, b, k, done, "↪️ 已接入补充")
	})
	var reply string
	var staged *pendingQuestion
	if item.attachment != nil {
		item.text, err = media.receive(turnCtx, b, item.attachment)
	}
	if err == nil {
		modelCtx = tools.WithTelegramQuestion(media.withSender(modelCtx, b, k), func(spec tools.TelegramQuestion) string {
			staged = newPendingQuestion(k, spec)
			return staged.text
		})
		reply, err = session.Reply(conversation.WithReplyTarget(modelCtx, item.questionContext), item.text)
	}
	cancel()
	if typingDone != nil {
		<-typingDone
	}
	finishProgress().log(turnLogger)
	stopProgress()
	retired.Wait()
	if deliverTurn(ctx, b, k, "answer", reply, err, staged, turnLogger) && err == nil {
		return staged
	}
	return nil
}

func deliverTurn(ctx context.Context, b *bot.Bot, k conversation.Key, deliveryKind, reply string, err error, question *pendingQuestion, turnLogger *zap.Logger) bool {
	if ctx.Err() != nil {
		return false
	}
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	sendStarted := time.Now()
	if err != nil {
		deliveryKind = "system_error"
		reason, detail := turnErrorDetails(err)
		turnLogger.Warn("turn failed", turnErrorFields(err, reason)...)
		err = sendTurnError(sendCtx, b, k, detail)
	} else if question != nil {
		deliveryKind = "question"
		err = question.send(sendCtx, b, reply)
	} else if deliveryKind == "answer" {
		err = sendFinalReply(sendCtx, b, k, reply, turnLogger)
	} else {
		err = sendPlainReply(sendCtx, b, k, reply)
	}
	cancel()
	duration := zap.Int64("elapsed_ms", time.Since(sendStarted).Milliseconds())
	if err == nil {
		turnLogger.Info("Telegram reply acknowledged", zap.String("kind", deliveryKind), duration)
	} else if ctx.Err() == nil {
		turnLogger.Warn("Telegram reply failed", zap.String("kind", deliveryKind), duration,
			zap.String("outcome", telegramRequestOutcome(err, false, "")), zap.String("error_type", fmt.Sprintf("%T", err)))
	}
	return err == nil
}

// Drain only the messages already available at this checkpoint. Messages
// arriving after the final checkpoint or exceeding the cap start a later turn.
func drainFollowUps(queue <-chan incoming, remaining int, pending chan<- incoming, active *pendingQuestion) (texts []string) {
	if len(pending) != 0 {
		return nil
	}
	for range remaining {
		select {
		case item := <-queue:
			if item.attachment != nil || item.command != "" || item.isQuestionInteraction(active) {
				pending <- item
				return texts
			}
			texts = append(texts, item.text)
		default:
			return texts
		}
	}
	return texts
}
