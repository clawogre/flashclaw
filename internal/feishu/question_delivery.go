package feishu

import (
	"context"
	"errors"

	lark "github.com/larksuite/oapi-sdk-go/v3"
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

func sendQuestionMessages(ctx context.Context, chat, source, key, post, card string,
	send func(context.Context, string, string, string) (string, string, error)) (string, error) {
	// A successful post must not consume the card's request budget.
	deliver := func(key, kind, content string) (string, string, error) {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		request, cancel := context.WithTimeout(ctx, progressTimeout)
		defer cancel()
		return send(request, key, kind, content)
	}
	postID, deliveredChat, err := deliver(key+":post", "post", post)
	if err != nil || !messageID.MatchString(postID) || postID == source || deliveredChat != chat {
		return "", errors.New("the Feishu question post has no confirmed receipt")
	}
	id, deliveredChat, err := deliver(key, "interactive", card)
	if err != nil || !messageID.MatchString(id) || id == source || id == postID || deliveredChat != chat {
		return "", errors.New("the Feishu question card has no confirmed receipt")
	}
	return id, nil
}
