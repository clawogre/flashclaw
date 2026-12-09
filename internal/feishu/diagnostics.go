package feishu

import (
	"context"
	"errors"
	"time"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/vision"
)

const (
	timeoutNoticeLimit     = 3 * time.Second
	modelFailureDiagnostic = "模型处理失败。"
)

var (
	errTurnFailed      = errors.New("feishu turn did not complete")
	errPostUnconfirmed = errors.New("feishu post delivery unconfirmed")
)

func (b bot) reportModelFailure(ctx context.Context, in incoming, err error, turnID string) {
	reason, detail := turnprogress.ModelTurnErrorDetails(err)
	if errors.Is(err, vision.ErrImageStoreUnavailable) {
		reason, detail = "image_replay_unavailable", "暂时无法读取此聊天的历史图片，本轮请求未发送。"
	} else if reason == "" {
		reason, detail = "model_error", "模型暂时没能给出答复。"
	}
	canceled := ctx.Err() == context.Canceled || errors.Is(err, context.Canceled) || errors.Is(err, conversation.ErrShutdown)
	switch {
	case canceled:
		reason = "canceled"
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		reason, detail = "upstream_timeout", "上游模型请求超时。"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		reason = "deadline_exceeded"
	}
	timestamp := turnprogress.LogTurnError(b.logger, "Feishu turn failed", err, modelFailureDiagnostic, reason, time.Now())
	if canceled {
		return
	}
	b.sendTurnNotice(ctx, in, detail, modelFailureDiagnostic, timestamp, turnID, reason)
}

func (b bot) reportFinalFailure(err error) {
	turnprogress.LogTurnError(b.logger, "Feishu reply failed", err, "无法确认飞书是否已收到答复。", "final_send_unconfirmed", time.Now())
}

func (b bot) sendTurnNotice(ctx context.Context, in incoming, detail, diagnostic, timestamp, turnID, reason string) {
	if ctx.Err() != nil || b.notice == nil {
		return
	}
	text := turnprogress.FormatTurnError(detail, diagnostic, timestamp, turnID, reason, b.telemetry.BuildVersion, turnprogress.MaxUTF16)
	post := richText(text)
	debugTracker(ctx).SetPhase(busyturn.Send)
	if err := b.notice(ctx, in, post); err != nil {
		turnprogress.LogTurnError(b.logger, "Feishu turn notice failed", err, "无法确认排障提示已送达。", "notice_send_failed", time.Now())
	}
}

func (b bot) reportTimerFailure(ctx context.Context, mapping feishuMapping, id int64, err error, turnID string) {
	reason, detail := turnprogress.VisualTurnErrorDetails(err)
	if reason == "" {
		reason, detail = turnprogress.ModelTurnErrorDetails(err)
	}
	if reason == "" {
		reason, detail = "model_error", "模型暂时没能给出答复。"
	}
	timestamp := turnprogress.LogTurnError(b.logger, "timer turn failed", err, modelFailureDiagnostic, reason, time.Now())
	if errors.Is(err, context.Canceled) {
		return
	}
	if b.timerPost == nil || !turnprogress.CanDeliverTurn(ctx, err) {
		return
	}
	text := turnprogress.FormatTurnError(detail, modelFailureDiagnostic, timestamp, turnID, reason, b.telemetry.BuildVersion, turnprogress.MaxUTF16)
	// Bound the single notice attempt and recheck ownership at delivery.
	ctx, cancel := context.WithTimeout(ctx, timeoutNoticeLimit)
	defer cancel()
	scope := mapping.Scope
	if _, err := b.bindTickers(ctx, mapping.Key, scope); err != nil || ctx.Err() != nil {
		return
	}
	key := tickerPostKey(mapping, id) + "\x00turn_error"
	post := richText(text)
	debugTracker(ctx).SetPhase(busyturn.Send)
	if err := b.timerPost(ctx, scope.ChatID, key, post); err != nil {
		turnprogress.LogTurnError(b.logger, "Feishu timer notice failed", err, "无法确认排障提示已送达。", "notice_send_failed", time.Now())
	}
}
