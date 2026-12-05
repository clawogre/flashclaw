package telegram

import (
	"context"
	"errors"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

var (
	errVisualPhotoSource      = errors.New("visual photo requires a human-sent Telegram message")
	errVisualPhotoUnavailable = errors.New("could not download Telegram visual photo")
)

type visualPhotoModelError struct{ cause error }

func (e *visualPhotoModelError) Error() string {
	return "visual model request failed: " + e.cause.Error()
}
func (e *visualPhotoModelError) Unwrap() error { return e.cause }

func turnErrorDetails(err error) (reason, detail string) {
	var visualFailure *visualPhotoModelError
	switch {
	case errors.Is(err, errMediaGroupUnavailable), errors.Is(err, errMediaGroupDownload):
		return "telegram_media_group_unavailable", "无法读取这组附件中的全部文件，请重新发送整组附件。"
	case errors.Is(err, errVisualPhotoSource):
		return "visual_photo_source", "未处理由机器人代发或自动转发的照片。请在当前话题亲自发送。"
	case errors.Is(err, errVisualPhotoUnavailable):
		return "visual_photo_unavailable", "未能从 Telegram 下载照片，模型没有看到图片。"
	}
	if reason, detail := turnprogress.VisualTurnErrorDetails(err); reason != "" {
		return reason, detail
	}
	if errors.Is(err, errReceiveMedia) {
		return "telegram_attachment_unavailable", "未能保存 Telegram 附件。请确认文件不超过 20 MiB，稍后重新发送。"
	}
	if reason, detail := turnprogress.ModelTurnErrorDetails(err); reason != "" {
		return reason, detail
	}
	if errors.As(err, &visualFailure) {
		return "visual_model_error", "没有收到图片分析结果。本轮未回退到纯文字。"
	}
	return "model_error", "模型暂时没能给出答复。"
}

// WithBuildVersion provides the running build version for Telegram diagnostics.
func WithBuildVersion(ctx context.Context, version string) context.Context {
	return turnprogress.WithBuildVersion(ctx, version)
}

func sendTurnError(ctx context.Context, b *bot.Bot, k conversation.Key, text string) error {
	m, err := sendTelegram(ctx, k.ChatID, outboxSendText, sendTimeout, b.SendMessage, &bot.SendMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		Text:            text,
		Entities: []models.MessageEntity{{
			Type: models.MessageEntityTypePre, Length: utf16Units(text),
		}},
	})
	noteBotMessage(ctx, m, err)
	// This is already a native Telegram message; never resend an uncertain result.
	return confirmSend(k, m, err)
}

func logTurnError(logger *zap.Logger, message string, err error, reason string, now time.Time) (diagnostic, timestamp string) {
	diagnostic = err.Error()
	timestamp = turnprogress.LogTurnError(logger, message, err, diagnostic, reason, now)
	return diagnostic, timestamp
}
