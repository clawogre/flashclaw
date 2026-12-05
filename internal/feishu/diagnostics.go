package feishu

import (
	"context"
	"errors"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/vision"
)

const timeoutNoticeLimit = 3 * time.Second

var (
	errTurnFailed      = errors.New("feishu turn did not complete")
	errPostUnconfirmed = errors.New("feishu post delivery unconfirmed")
)

func (b bot) reportModelFailure(ctx context.Context, queueTurn queuedTurnContext, in incoming, err error, turnID string) {
	reason, detail := turnprogress.SharedTurnErrorDetails(err)
	if errors.Is(err, vision.ErrImageStoreUnavailable) {
		reason, detail = "image_replay_unavailable", "暂时无法读取此聊天的历史图片，本轮请求未发送。"
	} else if reason == "" {
		reason, detail = "model_error", "模型暂时没能给出答复。"
	}
	canceled := ctx.Err() == context.Canceled || errors.Is(err, context.Canceled) || errors.Is(err, conversation.ErrShutdown) ||
		(queueTurn.parent != nil && queueTurn.parent.Err() == context.Canceled)
	localTimeout := queueTurn.parent != nil && context.Cause(queueTurn) == errTurnTimeout
	switch {
	case canceled:
		reason = "canceled"
	case localTimeout:
		reason, detail = "turn_timeout", "本轮已达到十分钟处理时限。"
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		reason, detail = "upstream_timeout", "上游模型请求超时。"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		reason = "deadline_exceeded"
	}
	const diagnostic = "模型处理失败。"
	timestamp := turnprogress.LogTurnError(b.logger, "Feishu turn failed", err, diagnostic, reason, time.Now())
	if canceled {
		return
	}
	if localTimeout {
		// Only the queue's own deadline may be replaced. Shutdown and any
		// deadline on the parent still bound this one notice attempt.
		noticeCtx, cancel := context.WithTimeout(queueTurn.parent, timeoutNoticeLimit)
		defer cancel()
		ctx = turnContext{noticeCtx}
	}
	b.sendTurnNotice(ctx, in, detail, diagnostic, timestamp, turnID, reason)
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
