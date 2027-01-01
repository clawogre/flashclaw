package feishu

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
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

func modelFailureCanceled(ctx context.Context, err error) bool {
	if ctx.Err() == context.Canceled || errors.Is(err, conversation.ErrShutdown) {
		return true
	}
	if !errors.Is(err, context.Canceled) {
		return false
	}
	// The error chain can retain Canceled even when inference observed the
	// transport, rather than the caller, interrupting a live request.
	diagnostic, observed := model.InferenceFailureDiagnostic(err)
	return !observed || diagnostic.Problem != model.InferenceReadInterrupted
}

func canDeliverModelFailure(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !modelFailureCanceled(ctx, err)
}

func (b bot) reportModelFailure(ctx context.Context, in incoming, key conversation.Key, scope feishuScope, err error, turnID string) {
	reason, detail := turnprogress.ModelTurnErrorDetails(err)
	if errors.Is(err, vision.ErrImageStoreUnavailable) {
		reason = "image_replay_unavailable"
	} else if reason == "" {
		reason = "model_error"
	}
	canceled := modelFailureCanceled(ctx, err)
	switch {
	case canceled:
		reason = "canceled"
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		reason = "upstream_timeout"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		reason = "deadline_exceeded"
	}
	diagnostic := modelFailureDiagnostic
	if reason == "compaction_failed" {
		diagnostic = detail
	}
	timestamp := turnprogress.LogTurnError(b.logger, "Feishu turn failed", err, diagnostic, reason, time.Now())
	if canceled || b.notice == nil {
		return
	}
	b.sendTurnNotice(ctx, in.chat, in.id+"\x00turn_error", err, timestamp, turnID, reason,
		func(ctx context.Context) bool { return b.matchesAuthorizedScope(ctx, key, scope) },
		func(ctx context.Context, post string) error { return b.notice(ctx, in, post) }, "Feishu turn notice failed")
}

func (b bot) reportFinalFailure(err error) {
	turnprogress.LogTurnError(b.logger, "Feishu reply failed", err, "无法确认飞书是否已收到答复。", "final_send_unconfirmed", time.Now())
}

type finalPostResponseKey struct{}

type finalPostReceiptKey struct{}

// The SDK calls Do synchronously, including when retrying a message POST.
// Each attempt owns its response, and a timeout leaves the last slot empty.
type finalPostResponse struct{ last *turnprogress.ReplyResponse }

func (r *finalPostResponse) Result() (status int, body string, complete bool) {
	if r.last == nil {
		return 0, "", false
	}
	return r.last.Result()
}

func beginFinalPostAttempt(req *http.Request) *turnprogress.ReplyResponse {
	capture, _ := req.Context().Value(finalPostResponseKey{}).(*finalPostResponse)
	if capture == nil || req.Method != http.MethodPost || req.URL.Path != "/open-apis/im/v1/messages" {
		return nil
	}
	capture.last = new(turnprogress.ReplyResponse)
	return capture.last
}

func sendWithFinalPostCapture(client *http.Client, req *http.Request) (*http.Response, error) {
	capture := beginFinalPostAttempt(req)
	resp, err := client.Do(req)
	if capture != nil && err == nil && resp != nil && resp.StatusCode != http.StatusGatewayTimeout {
		resp, err = capture.Capture(resp)
	}
	captureArtifactResponse(req, resp, err, capture)
	return resp, err
}

func checkPostReceipt(resp *larkim.CreateMessageResp, cause error, capture *finalPostResponse, chat string, strict bool) (id, actualChat, reason string, err error) {
	_, original, _ := capture.Result()
	if resp != nil && resp.ApiResp != nil {
		status := resp.StatusCode
		if utf8.Valid(resp.RawBody) && len(resp.RawBody) != 0 {
			original = string(resp.RawBody)
		}
		if resp.Data != nil {
			id, actualChat = value(resp.Data.MessageId), value(resp.Data.ChatId)
		}
		if cause == nil && status >= 200 && status < 300 && resp.Success() {
			switch {
			case strict && !hasExplicitMessageSuccessCode(resp.RawBody):
				reason = "missing_success_code"
			case id == "":
				reason = "receipt_unconfirmed"
			case !messageID.MatchString(id):
				reason = "invalid_message_id"
			case actualChat == "":
				reason = "receipt_chat_missing"
			case actualChat != chat:
				reason = "receipt_chat_mismatch"
			default:
				return id, actualChat, "", nil
			}
			return id, actualChat, reason, &turnprogress.ReplyDeliveryError{Outcome: "unconfirmed", Cause: errPostUnconfirmed}
		}
		if resp.Code != 0 && resp.Code != 230049 && id == "" && (status >= 200 && status < 300 || status >= 400 && status < 500) {
			return id, actualChat, "api_error", &turnprogress.ReplyDeliveryError{Outcome: "rejected", Original: original, Cause: errPostUnconfirmed}
		}
		if resp.Code == 0 && (status >= 200 && status < 300 || strict && id != "" && actualChat != "") {
			original = "" // A message receipt is not an upstream error.
		}
	}
	if cause == nil {
		cause = errPostUnconfirmed
	}
	return id, actualChat, "receipt_unconfirmed", &turnprogress.ReplyDeliveryError{Outcome: "unconfirmed", Original: original, Cause: errors.Join(errPostUnconfirmed, cause)}
}

// The SDK's integer field cannot distinguish absent or null code from zero.
func hasExplicitMessageSuccessCode(raw []byte) bool {
	var envelope struct {
		Code *int `json:"code"`
	}
	return jsonv2.Unmarshal(raw, &envelope) == nil && envelope.Code != nil && *envelope.Code == 0
}

func (b bot) reportReplyDeliveryFailure(ctx context.Context, chat, uuidKey, turnID string, err error,
	authorized func(context.Context) bool, send func(context.Context, string) error) {
	if _, ok := errors.AsType[*artifactStatusNoticeError](err); ok {
		return // The formal post was acknowledged; only its attachment notice failed.
	}
	outcome, original := "unconfirmed", ""
	detail := "飞书未确认正文送达。正文可能已送达，不会重发。"
	if failure, ok := errors.AsType[*turnprogress.ReplyDeliveryError](err); ok {
		outcome, original = failure.Outcome, failure.Original
		if outcome == "rejected" {
			detail = "飞书拒绝发送正文。"
		}
	}
	reason := "final_send_" + outcome
	timestamp := turnprogress.LogTurnError(b.logger, "Feishu reply failed", err, detail, reason, time.Now())
	logNotice := func(result string) { b.logger.Debug("Feishu final reply error notice", zap.String("outcome", result)) }
	if send == nil || ctx.Err() != nil || !authorized(ctx) {
		logNotice("not_attempted")
		return
	}
	plan := turnprogress.PlanTurnError(detail, original, timestamp, turnID, reason, b.telemetry.BuildVersion,
		turnErrorPostBytes, func(text string) bool { return turnErrorPostFits(chat, uuidKey, text) })
	text := plan.Text
	if plan.Attachment != "" {
		confirmed := b.sendTurnErrorFile(ctx, chat, uuidKey+"\x00txt", plan.Attachment, authorized)
		b.logger.Debug("Feishu final reply error attachment", zap.Bool("confirmed", confirmed))
		text = plan.AfterUpload(confirmed)
	}
	if ctx.Err() != nil || !authorized(ctx) {
		logNotice("not_attempted")
		return
	}
	request, cancel := context.WithTimeout(ctx, timeoutNoticeLimit)
	defer cancel()
	if err := send(context.WithValue(request, finalPostReceiptKey{}, true), plainPost(text)); err != nil {
		result := "unconfirmed"
		if failure, ok := errors.AsType[*turnprogress.ReplyDeliveryError](err); ok {
			result = failure.Outcome
		}
		logNotice(result)
		turnprogress.LogTurnError(b.logger, "Feishu final reply error notice failed", err, "无法确认排障提示已送达。", "notice_send_failed", time.Now())
		return
	}
	logNotice("acknowledged")
}

func turnErrorPostFits(chat, uuidKey, text string) bool {
	body, err := json.Marshal(createMessageBody(chat, uuidKey, "post", plainPost(text)))
	return err == nil && len(body) <= turnErrorPostBytes
}

func (b bot) sendTurnNotice(ctx context.Context, chat, uuidKey string, failure error, timestamp, turnID, reason string,
	authorized func(context.Context) bool, send func(context.Context, string) error, failureLog string,
) {
	if ctx.Err() != nil || !authorized(ctx) {
		return
	}
	plan := turnprogress.PlanModelTurnError(failure, "", timestamp, turnID, reason, b.telemetry.BuildVersion,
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
// corroborate the uploaded file, not just the HTTP status or a message ID.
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
	failure, _ := artifactReceipt(resp, chat, "file", string(content), turnprogress.TurnErrorFilename, zap.NewNop())
	return failure == ""
}

func (b bot) reportTimerFailure(ctx context.Context, mapping feishuMapping, id int64, err error, turnID string) {
	reason, _ := turnprogress.VisualTurnErrorDetails(err)
	if reason == "" {
		reason, _ = turnprogress.ModelTurnErrorDetails(err)
	}
	if reason == "" {
		reason = "model_error"
	}
	timestamp := turnprogress.LogTurnError(b.logger, "timer turn failed", err, modelFailureDiagnostic, reason, time.Now())
	if b.timerPost == nil || !canDeliverModelFailure(ctx, err) {
		return
	}
	// Recheck the durable claim's original scope before both the upload and
	// the notice. A separate notice deadline still allows reporting an
	// unconfirmed file send instead of retrying it.
	scope := mapping.Scope
	key := tickerPostKey(mapping, id) + "\x00turn_error"
	b.sendTurnNotice(ctx, scope.ChatID, key, err, timestamp, turnID, reason,
		func(ctx context.Context) bool { return id > 0 && b.matchesAuthorizedScope(ctx, mapping.Key, scope) },
		func(ctx context.Context, post string) error {
			request, cancel := context.WithTimeout(ctx, timeoutNoticeLimit)
			defer cancel()
			return b.timerPost(request, scope.ChatID, key, post)
		}, "Feishu timer notice failed")
}
