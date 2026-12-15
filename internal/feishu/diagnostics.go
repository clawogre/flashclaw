package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/vision"
)

const (
	timeoutNoticeLimit     = 3 * time.Second
	modelFailureDiagnostic = "模型处理失败。"
	// Feishu documents a 30 KB request-body limit for posts. Include both
	// levels of JSON serialization and the actual recipient in that budget.
	// https://open.feishu.cn/document/server-docs/im-v1/message/create.md
	turnErrorPostBytes = 30 * 1024
)

var (
	errTurnFailed      = errors.New("feishu turn did not complete")
	errPostUnconfirmed = errors.New("feishu post delivery unconfirmed")
)

func (b bot) reportModelFailure(ctx context.Context, in incoming, key conversation.Key, scope feishuScope, err error, turnID string) {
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
	if canceled || b.notice == nil {
		return
	}
	b.sendTurnNotice(ctx, in.chat, in.id+"\x00turn_error", err, detail, timestamp, turnID, reason,
		func(ctx context.Context) bool { return b.matchesAuthorizedScope(ctx, key, scope) },
		func(ctx context.Context, post string) error { return b.notice(ctx, in, post) }, "Feishu turn notice failed")
}

func (b bot) reportFinalFailure(err error) {
	turnprogress.LogTurnError(b.logger, "Feishu reply failed", err, "无法确认飞书是否已收到答复。", "final_send_unconfirmed", time.Now())
}

func turnErrorPostFits(chat, uuidKey, text string) bool {
	body, err := json.Marshal(createMessageBody(chat, uuidKey, "post", plainPost(text)))
	return err == nil && len(body) <= turnErrorPostBytes
}

func (b bot) sendTurnNotice(ctx context.Context, chat, uuidKey string, failure error, detail, timestamp, turnID, reason string,
	authorized func(context.Context) bool, send func(context.Context, string) error, failureLog string,
) {
	if ctx.Err() != nil || !authorized(ctx) {
		return
	}
	plan := turnprogress.PlanModelTurnError(failure, detail, "", timestamp, turnID, reason, b.telemetry.BuildVersion,
		turnErrorPostBytes, func(text string) bool { return turnErrorPostFits(chat, uuidKey, text) })
	debugTracker(ctx).SetPhase(busyturn.Send)
	text := plan.Text
	if plan.Attachment != "" {
		confirmed := b.sendTurnErrorFile(ctx, chat, uuidKey+"\x00txt", plan.Attachment, authorized)
		text = plan.AfterUpload(confirmed)
	}
	if ctx.Err() != nil || !authorized(ctx) {
		return
	}
	if err := send(ctx, plainPost(text)); err != nil {
		turnprogress.LogTurnError(b.logger, failureLog, err, "无法确认排障提示已送达。", "notice_send_failed", time.Now())
	}
}

// Keep the original in memory and never send it through the artifact logging
// path or ask the model to reproduce it. The receipt must match the chat and
// the uploaded file key, not just the HTTP status or a message ID.
func (b bot) sendTurnErrorFile(ctx context.Context, chat, uuidKey, original string, authorized func(context.Context) bool) bool {
	if b.artifactAPI == nil || ctx.Err() != nil || !authorized(ctx) {
		return false
	}
	// Reuse the upload transport's no-redirect rule without enabling its
	// artifact capture/logger.
	ctx = context.WithValue(ctx, artifactRequestKey{}, true)
	upload, finishUpload := context.WithTimeout(ctx, fileRequestLimit)
	key, err := uploadArtifactFile(upload, b.artifactAPI, artifactUploadReader{artifactReader{upload, strings.NewReader(original)}, turnprogress.TurnErrorFilename})
	finishUpload()
	if err != nil || ctx.Err() != nil || !authorized(ctx) {
		return false
	}
	content, _ := json.Marshal(map[string]string{"file_key": key})
	publish, finishPublish := context.WithTimeout(ctx, sdkRequestTimeout)
	defer finishPublish()
	resp, err := requestMessage(publish, b.artifactAPI, chat, uuidKey, "file", string(content))
	if err != nil || resp == nil || resp.ApiResp == nil {
		return false
	}
	failure, _ := artifactReceipt(resp, chat, "file", string(content), zap.NewNop())
	return failure == ""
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
	// Recheck the durable claim's original scope before both the upload and
	// the notice. A separate notice deadline still allows reporting an
	// unconfirmed file send instead of retrying it.
	scope := mapping.Scope
	key := tickerPostKey(mapping, id) + "\x00turn_error"
	b.sendTurnNotice(ctx, scope.ChatID, key, err, detail, timestamp, turnID, reason,
		func(ctx context.Context) bool { return id > 0 && b.matchesAuthorizedScope(ctx, mapping.Key, scope) },
		func(ctx context.Context, post string) error {
			request, cancel := context.WithTimeout(ctx, timeoutNoticeLimit)
			defer cancel()
			return b.timerPost(request, scope.ChatID, key, post)
		}, "Feishu timer notice failed")
}
