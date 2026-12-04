package feishu

import (
	"context"
	"errors"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

var (
	errTurnFailed      = errors.New("Feishu turn did not complete")
	errPostUnconfirmed = errors.New("Feishu post delivery unconfirmed")
)

func (b bot) reportModelFailure(ctx context.Context, in incoming, err error, turnID string) {
	reason, detail := turnprogress.SharedTurnErrorDetails(err)
	if reason == "" {
		reason, detail = "model_error", "模型暂时没能给出答复。"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		reason, detail = "deadline_exceeded", "处理超时。"
	}
	canceled := errors.Is(err, context.Canceled) || errors.Is(err, conversation.ErrShutdown)
	if canceled {
		reason = "canceled"
	}
	timestamp := turnprogress.LogTurnError(b.logger, "Feishu turn failed", err, "模型处理失败。", reason, time.Now())
	if !canceled {
		b.sendTurnNotice(ctx, in, detail, "模型处理失败。", timestamp, turnID, reason)
	}
}

func (b bot) reportFinalFailure(err error) {
	turnprogress.LogTurnError(b.logger, "Feishu reply failed", err, "无法确认飞书是否已收到答复。", "final_send_unconfirmed", time.Now())
}

func (b bot) sendTurnNotice(ctx context.Context, in incoming, detail, diagnostic, timestamp, turnID, reason string) {
	if ctx.Err() != nil || b.notice == nil {
		return
	}
	text := turnprogress.FormatTurnError(detail, diagnostic, timestamp, turnID, reason, b.telemetry.BuildVersion, turnprogress.MaxUTF16)
	if err := b.notice(ctx, in, encodeSingleNodePost("text", text)); err != nil {
		turnprogress.LogTurnError(b.logger, "Feishu turn notice failed", err, "无法确认排障提示已送达。", "notice_send_failed", time.Now())
	}
}
