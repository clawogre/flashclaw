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

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"
)

const (
	maxTopics    = 32
	topicQueue   = 8
	dedupeWindow = 256
	modelTimeout = 45 * time.Second
	sendTimeout  = 12 * time.Second
)

type incoming struct {
	messageID int
	text      string
}

// Run uses one polling handler to enqueue updates in order. Workers reply in
// order within a topic; a slow topic doesn't block other topic workers.
func Run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.History, logger *zap.Logger) error {
	return run(ctx, token, chatID, userID, model, history, logger)
}

func run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, history conversation.History, logger *zap.Logger, opts ...bot.Option) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ctx = withMessagePacer(ctx, chatID < 0)
	var workers sync.WaitGroup
	topics := make(map[conversation.Key]chan incoming)
	recent := make(map[int64]struct{})
	var ids [dedupeWindow]int64
	nextID := 0
	handle := func(_ context.Context, b *bot.Bot, u *models.Update) {
		k, item, ok := route(u.Message, chatID, userID)
		if !ok || ctx.Err() != nil {
			return
		}
		if _, seen := recent[u.ID]; seen {
			return
		}
		queue := topics[k]
		if queue == nil {
			if len(topics) >= maxTopics {
				logger.Warn("topic limit reached; message skipped")
				return
			}
			queue = make(chan incoming, topicQueue)
			topics[k] = queue
			workers.Go(func() { serve(ctx, b, k, queue, model, history, logger) })
		}
		select {
		case queue <- item:
			delete(recent, ids[nextID])
			ids[nextID] = u.ID
			recent[u.ID] = struct{}{}
			nextID = (nextID + 1) % dedupeWindow
		default:
			logger.Warn("topic queue full; message skipped")
		}
	}
	// Telegram embeds the bot token in request URLs. Never follow redirects.
	httpClient := &http.Client{
		Timeout:       55 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	opts = append([]bot.Option{bot.WithHTTPClient(50*time.Second, httpClient)}, opts...)
	opts = append(opts, bot.WithWorkers(1), bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message"}), bot.WithDefaultHandler(handle),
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
	logger.Info("FlashClaw polling started")
	b.Start(ctx)
	stop()
	workers.Wait()
	return nil
}

func route(m *models.Message, chatID, userID int64) (conversation.Key, incoming, bool) {
	if m == nil || m.Chat.ID != chatID || m.From == nil || m.From.ID != userID || m.From.IsBot || m.SenderChat != nil || m.ID <= 0 {
		return conversation.Key{}, incoming{}, false
	}
	text := strings.TrimSpace(m.Text)
	if text == "" || strings.HasPrefix(text, "/") {
		return conversation.Key{}, incoming{}, false
	}
	// Omit message_thread_id in General / non-topic chats; reply_parameters
	// still ties the response to the original message.
	k := conversation.Key{ChatID: m.Chat.ID}
	if m.IsTopicMessage && m.MessageThreadID > 1 {
		k.ThreadID = m.MessageThreadID
	}
	return k, incoming{messageID: m.ID, text: text}, true
}

func serve(ctx context.Context, b *bot.Bot, k conversation.Key, queue <-chan incoming, model conversation.Model, history conversation.History, logger *zap.Logger) {
	session := conversation.New(model, history, k)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case item := <-queue:
			turnLogger := logger.With(zap.String("turn_id", rand.Text()))
			allowTyping := markReceived(ctx, b, k, item.messageID)
			if ctx.Err() != nil {
				return
			}
			turnCtx, cancel := context.WithTimeout(ctx, modelTimeout)
			var typingDone chan struct{}
			if allowTyping {
				typingDone = make(chan struct{})
				go func() {
					defer close(typingDone)
					keepTyping(turnCtx, b, k, typingRefresh)
				}()
			}
			reportSummary, reportActivity, finishProgress := startTurnProgress(ctx, b, k, item.messageID)
			progressCtx := tools.WithActivitySink(conversation.WithReasoningSummarySink(turnCtx, reportSummary), reportActivity)
			reply, err := session.Reply(progressCtx, item.text)
			cancel()
			if typingDone != nil {
				<-typingDone
			}
			finishProgress().log(turnLogger)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if errors.Is(err, conversation.ErrHistory) {
					turnLogger.Warn("conversation history failed", zap.String("operation", err.Error()))
					reply = "暂时无法读写对话记录，请稍后重试。"
				} else {
					turnLogger.Warn("model reply failed", zap.String("error_type", fmt.Sprintf("%T", err)))
					switch {
					case errors.Is(err, codex.ErrLoginRequired):
						reply = "Codex 登录已失效，请重新运行 flashclaw login。"
					case errors.Is(err, codex.ErrQuota):
						reply = "Codex 额度已用尽，或当前套餐不包含此用量。"
					case errors.Is(err, codex.ErrRateLimited):
						reply = "Codex 请求过于频繁，请稍后重试。"
					case errors.Is(err, codex.ErrProtocol):
						reply = "Codex 返回了无法完成的响应，请检查模型后端。"
					default:
						reply = "模型暂时没能回复，请稍后重试。"
					}
				}
			}
			sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
			err = sendFinalReply(sendCtx, b, k, item.messageID, reply, turnLogger)
			cancel()
			if err != nil && ctx.Err() == nil {
				turnLogger.Warn("Telegram reply failed", zap.String("outcome", telegramRequestOutcome(err, false, "")), zap.String("error_type", fmt.Sprintf("%T", err)))
			}
		}
	}
}
