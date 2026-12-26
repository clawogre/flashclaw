package telegram

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/artifact"
	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/turnprogress"
)

type finalReply struct {
	text             string
	entities         []models.MessageEntity
	question         *pendingQuestion
	media            *mediaTransport
	attachments      []artifact.Directive
	attachmentNotice string
	attachmentGuard  *attachmentSendGuard
	authorizeSend    func(context.Context) bool
	onSendResult     func(*models.Message, error)
}

func (reply *finalReply) prepareAttachments(text string, media *mediaTransport) string {
	body, files, invalid := artifact.Trailer(text)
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

func sendFinalReply(ctx context.Context, b *bot.Bot, k conversation.Key, reply string, _ *zap.Logger) (*models.Message, error) {
	m, _, err := sendLoggedFinalReply(ctx, k, nil, func(request context.Context) (*models.Message, error) {
		return sendRichReply(request, b, k, func() models.InputRichMessage { return models.InputRichMessage{Markdown: reply} })
	})
	return m, err
}

type telegramSendResponseKey struct{}

// A new slot is installed before each actual HTTP attempt, even when there is
// no response. A previous rate-limit response cannot classify a later attempt.
type telegramSendResponse struct {
	method string
	last   atomic.Pointer[turnprogress.ReplyResponse]
}

func (c *telegramSendResponse) result() (status int, original string, complete bool) {
	if last := c.last.Load(); last != nil {
		return last.Result()
	}
	return 0, "", false
}

func observeTelegramSend(ctx context.Context, method string, onAttempt func(int)) (context.Context, *telegramRequestObservation, *telegramSendResponse) {
	capture := &telegramSendResponse{method: method}
	request, observation := observeTelegramRequest(context.WithValue(ctx, telegramSendResponseKey{}, capture), onAttempt)
	return request, observation, capture
}

func sendLoggedFinalReply(ctx context.Context, k conversation.Key, onAttempt func(int), deliver func(context.Context) (*models.Message, error)) (*models.Message, int, error) {
	logTelegramReplyReceipt(ctx, k, "rich", "submitted", nil)
	request, observation, capture := observeTelegramSend(ctx, "sendRichMessage", func(attempt int) {
		logTelegramReplyReceipt(ctx, k, "rich", "attempted", nil, zap.Int("attempt", attempt))
		if onAttempt != nil {
			onAttempt(attempt)
		}
	})
	m, err := deliver(request)
	attempts := observation.count()
	outcome := telegramRequestOutcome(err, err == nil, "acknowledged")
	fields := []zap.Field{zap.Int("attempt_count", attempts), zap.String("reason", outcome)}
	if err == nil {
		logTelegramReplyReceipt(ctx, k, "rich", "acknowledged", m, fields...)
		return m, attempts, nil
	}
	status, original, complete := capture.result()
	verdict, original, code := classifyTelegramSendFailure(err, attempts, status, original, complete)
	if status != 0 {
		fields = append(fields, zap.Int("http_status", status))
	}
	if code != 0 {
		fields = append(fields, zap.Int("platform_code", code))
	}
	logOutcome := verdict
	if attempts != 0 && outcome == "canceled" {
		logOutcome = outcome
	}
	logTelegramReplyReceipt(ctx, k, "rich", logOutcome, m, append(fields, zap.String("delivery_status", verdict))...)
	return m, attempts, &turnprogress.ReplyDeliveryError{Outcome: verdict, Original: original, Cause: err}
}

func classifyTelegramSendFailure(err error, attempts, status int, original string, complete bool) (verdict, diagnostic string, code int) {
	verdict = "unconfirmed"
	if attempts == 0 {
		return "not_attempted", "", 0
	}
	var response struct {
		OK     *bool           `json:"ok"`
		Code   json.RawMessage `json:"error_code"`
		Result json.RawMessage `json:"result"`
	}
	hasOK := complete && jsonv2.Unmarshal([]byte(original), &response) == nil && response.OK != nil
	if hasOK && *response.OK {
		// The status can make delivery uncertain, but the receipt is not an
		// error body and may contain the entire answer and chat metadata.
		return verdict, "", 0
	}
	var platformCode int
	platformError := hasOK && json.Unmarshal(response.Code, &platformCode) == nil && platformCode != 0 &&
		(len(response.Result) == 0 || string(response.Result) == "null")
	if platformError {
		code = platformCode
	}
	if platformError && status >= http.StatusBadRequest && status < http.StatusInternalServerError && code == status {
		verdict = "rejected"
	} else if status == 0 && telegramRequestOutcome(err, false, "") == "api_error" {
		// Callers without the production transport can only expose the SDK error.
		if errors.Is(err, bot.ErrorBadRequest) || errors.Is(err, bot.ErrorUnauthorized) ||
			errors.Is(err, bot.ErrorForbidden) || errors.Is(err, bot.ErrorNotFound) {
			verdict, original = "rejected", err.Error()
		}
	} else if !platformError && (status == http.StatusOK || !complete) {
		// Do not expose a successful-looking receipt as an upstream error.
		original = ""
	}
	return verdict, original, code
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
