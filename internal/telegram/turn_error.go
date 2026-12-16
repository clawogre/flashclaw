package telegram

import (
	"context"
	"errors"
	"strings"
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
	if _, ok := errors.AsType[*visualPhotoModelError](err); ok {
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

func sendTurnErrorDiagnostic(ctx context.Context, b *bot.Bot, k conversation.Key, notice turnprogress.TurnErrorNotice) error {
	if notice.Attachment == "" {
		return sendTurnError(ctx, b, k, notice.Text)
	}
	// Make one upload attempt through the same topic outbox as normal files.
	// Do not claim that the attachment was delivered without a file receipt.
	msg, uploadErr := queueTelegramMessage(ctx, k.ChatID, outboxSendDocument, sendTimeout, progressVersion{}, func(request context.Context) (*models.Message, error) {
		return b.SendDocument(request, &bot.SendDocumentParams{
			ChatID: k.ChatID, MessageThreadID: k.ThreadID,
			Document: &models.InputFileUpload{Filename: turnprogress.TurnErrorFilename, Data: strings.NewReader(notice.Attachment)},
		})
	})
	noteBotMessage(ctx, msg, uploadErr)
	uploadErr = confirmSend(k, msg, uploadErr)
	if uploadErr == nil && (msg.Document == nil || msg.Document.FileID == "") {
		uploadErr = errTelegramUnconfirmed
	}
	return errors.Join(uploadErr, sendTurnError(ctx, b, k, notice.AfterUpload(uploadErr == nil)))
}

func logTurnError(logger *zap.Logger, message string, err error, reason string, now time.Time) (diagnostic, timestamp string) {
	diagnostic = err.Error()
	timestamp = turnprogress.LogTurnError(logger, message, err, diagnostic, reason, now)
	return diagnostic, timestamp
}

func reportReplyDeliveryFailure(ctx context.Context, b *bot.Bot, k conversation.Key, failure *turnprogress.ReplyDeliveryError, turnID string, logger *zap.Logger) {
	detail := "Telegram 未确认正文送达。正文可能已送达，不会重发。"
	switch failure.Outcome {
	case "rejected":
		detail = "Telegram 拒绝发送正文。"
	case "not_attempted":
		detail = "正文未发起发送。"
	}
	reason := "final_send_" + failure.Outcome
	timestamp := turnprogress.LogTurnError(logger, "Telegram final reply delivery failed", failure.Cause, detail, reason, time.Now())
	if ctx.Err() != nil {
		logger.Warn("Telegram final reply error notice", zap.String("outcome", "not_attempted"), zap.String("reason", "context_ended"))
		return
	}
	notice := turnprogress.PlanTurnError(detail, failure.Original, timestamp, turnID, reason, turnprogress.BuildVersion(ctx),
		turnProgressMaxUTF16*3, func(text string) bool { return utf16Units(text) <= turnProgressMaxUTF16 })
	err := sendTurnErrorDiagnostic(ctx, b, k, notice)
	logger.Info("Telegram final reply error notice", zap.String("outcome", telegramRequestOutcome(err, err == nil, "acknowledged")))
}
