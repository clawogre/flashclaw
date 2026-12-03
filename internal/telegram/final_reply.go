package telegram

import (
	"context"
	"errors"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type finalReply struct {
	text             string
	entities         []models.MessageEntity
	question         *pendingQuestion
	media            *mediaTransport
	attachments      []outboundAttachment
	attachmentNotice string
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
		return reply.media.sendFinalAttachments(ctx, b, k, reply.text, reply.attachments, logger)
	}
	_, err := sendFinalReply(ctx, b, k, reply.text, logger)
	return reply.attachmentNotice, err
}

func sendFinalReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, logger *zap.Logger) (*models.Message, error) {
	m, err := sendRichReply(ctx, b, k, models.InputRichMessage{Markdown: reply})
	reason := finalReplyFallbackReason(err)
	if reason == "" || ctx.Err() != nil {
		return m, err
	}
	if logger != nil {
		logger.Warn("Telegram rich reply rejected; falling back to plain text", zap.String("reason", reason))
	}
	return sendPlainReply(ctx, b, k, reply)
}

func sendRichReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply models.InputRichMessage) (*models.Message, error) {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return nil, err
	}
	m, err := b.SendRichMessage(ctx, &bot.SendRichMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		RichMessage:     reply,
	})
	noteBotMessage(ctx, m, err)
	noteTelegramThrottle(ctx, err)
	return m, confirmSend(k, m, err)
}

func sendPlainReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, entities ...models.MessageEntity) (*models.Message, error) {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return nil, err
	}
	return sendPacedPlainReply(ctx, b, k, reply, entities...)
}

// sendPacedPlainReply is used only after the caller acquires a message slot.
func sendPacedPlainReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, entities ...models.MessageEntity) (*models.Message, error) {
	m, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		Text:            reply,
		Entities:        entities,
	})
	noteBotMessage(ctx, m, err)
	noteTelegramThrottle(ctx, err)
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
