package feishu

import (
	"context"
	"errors"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func questionSender(api *lark.Client) func(context.Context, incoming, int, string, string) (string, error) {
	return func(ctx context.Context, in incoming, number int, post, card string) (string, error) {
		return sendQuestionMessages(ctx, in.chat, in.id, questionReplyKey(in.id, number), post, card,
			func(request context.Context, key, kind, content string) (string, string, error) {
				resp, err := sendReply(request, api, in.id, kind, key, content)
				if err != nil || resp.ApiResp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Data == nil {
					return "", "", errors.New("the Feishu question reply failed")
				}
				return value(resp.Data.MessageId), value(resp.Data.ChatId), nil
			})
	}
}

func directQuestionSender(api *lark.Client) func(context.Context, string, string, string, string) (string, error) {
	return func(ctx context.Context, chat, key, post, card string) (string, error) {
		return sendQuestionMessages(ctx, chat, "", key, post, card, func(request context.Context, key, kind, content string) (string, string, error) {
			return createMessage(request, api, chat, key, kind, content)
		})
	}
}

type questionDeliveryIDKey struct{}

func sendQuestionMessages(ctx context.Context, chat, source, key, post, card string,
	send func(context.Context, string, string, string) (string, string, error)) (string, error) {
	// A successful post must not consume the card's request budget.
	deliver := func(key, kind, content string) (string, string, bool, error) {
		if err := ctx.Err(); err != nil {
			return "", "", false, err
		}
		request, cancel := context.WithTimeout(ctx, progressTimeout)
		defer cancel()
		id, chat, err := send(request, key, kind, content)
		return id, chat, true, err
	}
	deliverConfirmed := func(key, kind, content, priorID string) (string, bool) {
		id, actualChat, attempted, err := deliver(key, kind, content)
		var reason string
		switch {
		case !attempted:
			reason = "context_ended"
		case err != nil:
			reason = "receipt_unavailable"
		case !messageID.MatchString(id):
			reason = "invalid_message_id"
		case id == source || id == priorID:
			reason = "reused_message_id"
		case actualChat == "":
			reason = "receipt_chat_missing"
		case actualChat != chat:
			reason = "receipt_chat_mismatch"
		}
		outcome := "acknowledged"
		if !attempted {
			outcome = "not_attempted"
		} else if reason != "" {
			outcome = "unconfirmed"
		}
		if questionID, _ := ctx.Value(questionDeliveryIDKey{}).(string); questionID != "" {
			servicelog.Debug(ctx, "Feishu question message receipt", zap.String("question_id", questionID),
				zap.String("delivery_operation", kind), zap.Bool("attempted", attempted), zap.String("outcome", outcome), zap.String("reason", reason),
				zap.String("expected_chat_id", chat), zap.String("receipt_chat_id", actualChat), zap.String("message_id", id))
		}
		return id, reason == ""
	}
	postID, confirmed := deliverConfirmed(key+":post", "post", post, "")
	if !confirmed {
		return "", errors.New("the Feishu question post has no confirmed receipt")
	}
	id, confirmed := deliverConfirmed(key, "interactive", card, postID)
	if !confirmed {
		return "", errors.New("the Feishu question card has no confirmed receipt")
	}
	return id, nil
}
