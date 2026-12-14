package telegram

import (
	"context"
	"errors"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

type finalReply struct {
	text             string
	entities         []models.MessageEntity
	question         *pendingQuestion
	media            *mediaTransport
	attachments      []outboundAttachment
	attachmentNotice string
	attachmentGuard  *attachmentSendGuard
	authorizeSend    func(context.Context) bool
	onSendResult     func(*models.Message, error)
}

func (reply *finalReply) prepareAttachments(text string, media *mediaTransport) string {
	body, files, invalid := attachmentTrailer(text)
	switch {
	case invalid:
		reply.attachmentNotice = attachmentValidationNotice
	case len(files) != 0 && media == nil:
		reply.attachmentNotice = attachmentContextNotice
	case len(files) != 0:
		reply.media, reply.attachments = media, files
	}
	if strings.TrimSpace(body) == "" && reply.attachmentNotice != "" {
		body, reply.attachmentNotice = reply.attachmentNotice, ""
	}
	return body
}

func (reply finalReply) send(ctx context.Context, b *bot.Bot, k conversation.Key, logger *zap.Logger) (string, error) {
	if len(reply.attachments) != 0 {
		if reply.attachmentGuard != nil {
			ctx = context.WithValue(ctx, attachmentSendGuardKey{}, reply.attachmentGuard)
		}
		return reply.media.sendFinalAttachments(ctx, b, k, reply.text, reply.attachments, logger)
	}
	message, err := sendFinalReply(ctx, b, k, reply.text, logger)
	if reply.onSendResult != nil {
		reply.onSendResult(message, err)
	}
	return reply.attachmentNotice, err
}

func sendFinalReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, logger *zap.Logger) (*models.Message, error) {
	send := func(format string, deliver func(context.Context) (*models.Message, error)) (*models.Message, error) {
		logTelegramReplyReceipt(ctx, k, format, "submitted", nil)
		request, observation := observeTelegramRequest(ctx, func(attempt int) {
			logTelegramReplyReceipt(ctx, k, format, "attempted", nil, zap.Int("attempt", attempt))
		})
		m, err := deliver(request)
		attempts := observation.count()
		outcome := telegramRequestOutcome(err, err == nil, "acknowledged")
		fields := []zap.Field{zap.Int("attempt_count", attempts)}
		if attempts == 0 {
			fields = append(fields, zap.String("reason", outcome))
			outcome = "not_attempted"
		}
		logTelegramReplyReceipt(ctx, k, format, outcome, m, fields...)
		return m, err
	}
	m, err := send("rich", func(ctx context.Context) (*models.Message, error) {
		return sendRichReply(ctx, b, k, func() models.InputRichMessage { return models.InputRichMessage{Markdown: reply} })
	})
	reason := finalReplyFallbackReason(err)
	if reason == "" || ctx.Err() != nil {
		return m, err
	}
	if logger != nil {
		logger.Warn("Telegram rich reply rejected; falling back to plain text", zap.String("reason", reason))
	}
	servicelog.Debug(ctx, "Telegram final reply fallback", zap.Int64("chat_id", k.ChatID), zap.Int("thread_id", k.ThreadID), zap.String("reason", reason))
	return send("plain", func(ctx context.Context) (*models.Message, error) {
		return sendPlainReply(ctx, b, k, reply)
	})
}

func logTelegramReplyReceipt(ctx context.Context, key conversation.Key, format, outcome string, receipt *models.Message, details ...zap.Field) {
	fields := []zap.Field{zap.Int64("chat_id", key.ChatID), zap.Int("thread_id", key.ThreadID), zap.String("format", format), zap.String("outcome", outcome)}
	if receipt != nil {
		fields = append(fields, zap.Int("message_id", receipt.ID), zap.Int64("receipt_chat_id", receipt.Chat.ID), zap.Int("receipt_thread_id", receipt.MessageThreadID))
	}
	servicelog.Debug(ctx, "Telegram final reply delivery", append(fields, details...)...)
}

func sendRichReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply func() models.InputRichMessage) (*models.Message, error) {
	m, err := queueTelegramMessage(ctx, k.ChatID, outboxSendRich, sendTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
		return b.SendRichMessage(request, &bot.SendRichMessageParams{
			ChatID:          k.ChatID,
			MessageThreadID: k.ThreadID,
			RichMessage:     reply(),
		})
	})
	noteBotMessage(ctx, m, err)
	return m, confirmSend(k, m, err)
}

func sendPlainReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, entities ...models.MessageEntity) (*models.Message, error) {
	m, err := sendTelegram(ctx, k.ChatID, outboxSendText, sendTimeout, b.SendMessage, &bot.SendMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		Text:            reply,
		Entities:        entities,
	})
	noteBotMessage(ctx, m, err)
	return m, confirmSend(k, m, err)
}

var errTelegramUnconfirmed = errors.New("message not acknowledged by Telegram")

func confirmSend(k conversation.Key, msg *models.Message, err error) error {
	if err == nil && !acknowledgesTopic(msg, k) {
		return errTelegramUnconfirmed
	}
	return err
}

func finalReplyFallbackReason(err error) string {
	// The pinned SDK wraps Bot API error codes directly. Transport failures
	// and malformed results (even after an accepted send) are not rejections.
	switch errors.Unwrap(err) {
	case bot.ErrorBadRequest:
		return "bad_request"
	case bot.ErrorNotFound:
		// A generic 404 may be about something other than the API method.
		// Only downgrade when the description identifies an unavailable method.
		description := strings.TrimPrefix(err.Error(), bot.ErrorNotFound.Error()+", ")
		description = strings.TrimSpace(strings.ToLower(description))
		description = strings.TrimSpace(strings.TrimPrefix(description, "not found:"))
		switch strings.TrimSuffix(description, ".") {
		case "method not found", "unknown method", "unsupported method", "method not supported", "method is not supported",
			"unknown method sendrichmessage", "unsupported method sendrichmessage", "method sendrichmessage not found",
			"sendrichmessage not found", "sendrichmessage is not supported":
			return "method_unsupported"
		}
	}
	return ""
}
