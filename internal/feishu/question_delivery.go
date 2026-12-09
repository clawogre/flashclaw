package feishu

import (
	"context"
	"errors"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

func questionSender(api *lark.Client) func(context.Context, incoming, int, string, string) (string, error) {
	return func(ctx context.Context, in incoming, number int, post, card string) (string, error) {
		return sendQuestionMessages(in.chat, in.id, questionReplyKey(in.id, number), post, card,
			func(key, kind, content string) (string, string, error) {
				resp, err := sendReply(ctx, api, in.id, kind, key, content)
				if err != nil || resp.ApiResp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Data == nil {
					return "", "", errors.New("the Feishu question reply failed")
				}
				return value(resp.Data.MessageId), value(resp.Data.ChatId), nil
			})
	}
}

func directQuestionSender(api *lark.Client) func(context.Context, string, string, string, string) (string, error) {
	return func(ctx context.Context, chat, key, post, card string) (string, error) {
		return sendQuestionMessages(chat, "", key, post, card, func(key, kind, content string) (string, string, error) {
			return createMessage(ctx, api, chat, key, kind, content)
		})
	}
}

func sendQuestionMessages(chat, source, key, post, card string,
	send func(key, kind, content string) (string, string, error)) (string, error) {
	postID, deliveredChat, err := send(key+":post", "post", post)
	if err != nil || !messageID.MatchString(postID) || postID == source || deliveredChat != chat {
		return "", errors.New("the Feishu question post has no confirmed receipt")
	}
	id, deliveredChat, err := send(key, "interactive", card)
	if err != nil || !messageID.MatchString(id) || id == source || id == postID || deliveredChat != chat {
		return "", errors.New("the Feishu question card has no confirmed receipt")
	}
	return id, nil
}
