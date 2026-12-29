package telegram

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
)

func incognitoMarkup(menu sqlite.IncognitoMenu, page int) models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0)
	for _, entry := range promptmenu.Buttons(menu, page) {
		rows = append(rows, []models.InlineKeyboardButton{{Text: entry.Label, CallbackData: entry.Data}})
	}
	return models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// Admission notices bypass the model worker, which may still be busy with the
// old turn. Queue them on the existing outbox without blocking polling.
func queueIncognitoAdmissionNotice(ctx context.Context, outbox *telegramOutbox, b *bot.Bot, k conversation.Key, sourceID int) error {
	params := &bot.SendMessageParams{
		ChatID: k.ChatID, MessageThreadID: k.ThreadID, Text: promptmenu.AdmissionRejected,
		ReplyParameters: &models.ReplyParameters{MessageID: sourceID, AllowSendingWithoutReply: true},
	}
	return outbox.enqueue(k.ChatID, &outboxOperation{
		kind: outboxSendText, ctx: ctx, timeout: sendTimeout,
		attempt: func(request context.Context) (*models.Message, error) {
			m, err := b.SendMessage(request, params)
			return m, confirmSend(k, m, err)
		},
	})
}

func sendIncognitoMenu(ctx context.Context, b *bot.Bot, k conversation.Key, menu sqlite.IncognitoMenu, info string) error {
	msg, err := sendTelegram(ctx, k.ChatID, outboxSendText, 5*time.Second, b.SendMessage, &bot.SendMessageParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Text: promptmenu.Heading + info, ReplyMarkup: incognitoMarkup(menu, 0)})
	if err != nil {
		return err
	}
	if !acknowledgesTopic(msg, k) || msg.ID == 0 {
		return errors.New("incognito menu receipt unavailable")
	}
	noteBotMessage(ctx, msg, nil)
	return nil
}

func handleIncognitoCallback(ctx context.Context, b *bot.Bot, storage *sqlite.Channels, q *models.CallbackQuery, userID int64, allowed map[int64]bool, logger *zap.Logger) {
	req, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	m := q.Message.Message
	if m == nil || !allowed[m.Chat.ID] || m.From == nil || m.From.ID != b.ID() {
		return
	}
	k, _, ok := routeMenuCallback(q, m.Chat.ID, userID, promptmenu.Prefix)
	token, revision, page, action, parsed := promptmenu.Parse(q.Data)
	if !ok || !parsed {
		return
	}
	identity := topicIdentity(b.ID(), userID, k)
	grant := authorizeTopics(b.ID(), userID, allowed)
	menu, err := storage.ChangeIncognito(req, identity, grant, token, revision, action)
	notice := ""
	switch {
	case err == nil:
	case errors.Is(err, sqlite.ErrPromptUnavailable):
		notice = "所选提示词已不可用，请重新选择。"
	case errors.Is(err, sqlite.ErrStalePromptSelection):
		notice = "此按钮已失效，请查看最新选项。"
		// Refresh the current card if a previous edit did not reach Telegram.
		menu, _ = storage.CurrentIncognito(req, identity, grant, token)
	default:
		notice = "暂时无法保存提示词选择，请重试。"
	}
	_, _ = b.AnswerCallbackQuery(req, &bot.AnswerCallbackQueryParams{CallbackQueryID: q.ID, Text: notice})
	if menu.Token == "" {
		return
	}
	text := promptmenu.Heading
	if menu.Confirmed {
		text = promptmenu.Confirmed
	}
	if _, err := b.EditMessageText(req, &bot.EditMessageTextParams{ChatID: k.ChatID, MessageID: m.ID, Text: text, ReplyMarkup: incognitoMarkup(menu, page)}); err != nil && req.Err() == nil {
		logger.Debug("Telegram incognito menu update failed", zap.String("message_id", strconv.Itoa(m.ID)))
	}
}
