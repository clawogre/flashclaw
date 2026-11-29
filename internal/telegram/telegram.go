package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	maxTopics    = 32
	topicQueue   = 8
	dedupeWindow = 256
	modelTimeout = 45 * time.Second
	sendTimeout  = 12 * time.Second
)

type key struct {
	chat   int64
	thread int
}
type incoming struct {
	messageID int
	text      string
}

// Run uses one polling handler to enqueue updates in order. Workers reply in
// order within a topic; a slow topic doesn't block other topic workers.
func Run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, logger *slog.Logger) error {
	return run(ctx, token, chatID, userID, model, logger)
}

func run(ctx context.Context, token string, chatID, userID int64, model conversation.Model, logger *slog.Logger, opts ...bot.Option) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var workers sync.WaitGroup
	topics := make(map[key]chan incoming)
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
			workers.Go(func() { serve(ctx, b, k, queue, model, logger) })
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
				logger.Warn("Telegram polling failed", "error_type", fmt.Sprintf("%T", err))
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

func route(m *models.Message, chatID, userID int64) (key, incoming, bool) {
	if m == nil || m.Chat.ID != chatID || m.From == nil || m.From.ID != userID || m.From.IsBot || m.SenderChat != nil || m.ID <= 0 {
		return key{}, incoming{}, false
	}
	text := strings.TrimSpace(m.Text)
	if text == "" || strings.HasPrefix(text, "/") {
		return key{}, incoming{}, false
	}
	// Omit message_thread_id in General / non-topic chats; reply_parameters
	// still ties the response to the original message.
	k := key{chat: m.Chat.ID}
	if m.IsTopicMessage && m.MessageThreadID > 1 {
		k.thread = m.MessageThreadID
	}
	return k, incoming{messageID: m.ID, text: text}, true
}

func serve(ctx context.Context, b *bot.Bot, k key, queue <-chan incoming, model conversation.Model, logger *slog.Logger) {
	session := conversation.New(model)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case item := <-queue:
			turnCtx, cancel := context.WithTimeout(ctx, modelTimeout)
			reply, err := session.Reply(turnCtx, item.text)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				logger.Warn("model reply failed", "error_type", fmt.Sprintf("%T", err))
				reply = "模型暂时没能回复，请稍后重试。"
			}
			sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
			_, err = b.SendMessage(sendCtx, &bot.SendMessageParams{
				ChatID:          k.chat,
				MessageThreadID: k.thread,
				Text:            reply,
				ReplyParameters: &models.ReplyParameters{MessageID: item.messageID},
			})
			cancel()
			if err != nil && ctx.Err() == nil {
				logger.Warn("Telegram reply failed", "error_type", fmt.Sprintf("%T", err))
			}
		}
	}
}
