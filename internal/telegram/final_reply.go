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

func sendFinalReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, logger *zap.Logger) error {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return err
	}
	_, err := b.SendRichMessage(ctx, &bot.SendRichMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		RichMessage:     models.InputRichMessage{Markdown: reply},
	})
	if noteTelegramThrottle(ctx, err) || err == nil {
		return err
	}
	reason := finalReplyFallbackReason(err)
	if reason == "" || ctx.Err() != nil {
		return err
	}
	if logger != nil {
		logger.Warn("Telegram rich reply rejected; falling back to plain text", zap.String("reason", reason))
	}
	return sendPlainReply(ctx, b, k, reply)
}

func sendPlainReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string) error {
	_, err := sendPlainText(ctx, b, k, reply, nil)
	return err
}

func sendPlainText(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, preview *models.LinkPreviewOptions) (*models.Message, error) {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return nil, err
	}
	msg, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:             k.ChatID,
		MessageThreadID:    k.ThreadID,
		Text:               reply,
		LinkPreviewOptions: preview,
	})
	noteTelegramThrottle(ctx, err)
	return msg, err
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
