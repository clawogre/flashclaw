package feishu

import (
	"context"
	"errors"
	"strconv"

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"flashclaw/internal/tools"
)

var errTimerQuestionUnavailable = errors.New("the Feishu timer question is unavailable")

func (b bot) withTimerQuestion(turnCtx context.Context, mapping feishuMapping, claimedID func() int64, delivered *bool) context.Context {
	qs := b.questions
	if qs == nil || qs.sendDirect == nil {
		return turnCtx
	}
	scope, key := mapping.Scope, mapping.Key
	generation, generationErr := b.scoped.History.ShellGeneration(turnCtx, key)
	var number int
	return tools.WithFeishuQuestion(turnCtx, func(ctx context.Context, spec tools.TelegramQuestion) error {
		id := claimedID()
		if id <= 0 || generationErr != nil {
			return errTimerQuestionUnavailable
		}
		if err := turnCtx.Err(); err != nil {
			return err
		}
		// Bound delivery by the worker lifetime even if the model detached its tool context.
		ctx, cancelTurn := context.WithCancel(ctx)
		defer cancelTurn()
		stop := context.AfterFunc(turnCtx, cancelTurn)
		defer stop()
		// Revalidate the exact mapping and generation before sending into the chat.
		check, cancel := context.WithTimeout(ctx, progressTimeout)
		defer cancel()
		allowed := b.matchesAuthorizedScope(check, key, scope)
		if err := check.Err(); err != nil {
			return err
		}
		if !allowed {
			return errTimerQuestionUnavailable
		}
		current, err := b.scoped.History.ShellGeneration(check, key)
		if canceled := check.Err(); canceled != nil {
			return canceled
		}
		if err != nil || current != generation || !b.matchesAuthorizedScope(check, key, scope) {
			if canceled := check.Err(); canceled != nil {
				return canceled
			}
			return errTimerQuestionUnavailable
		}
		number++
		sendKey := "question\x00" + tickerPostKey(mapping, id) + "\x00" + strconv.Itoa(number)
		err = qs.askCard(ctx, scope, spec, func(ctx context.Context, content string) (string, error) {
			return qs.sendDirect(ctx, scope.ChatID, sendKey, content)
		})
		*delivered = err == nil
		return err
	})
}

func directQuestionSender(api *lark.Client) func(context.Context, string, string, string) (string, error) {
	return func(ctx context.Context, chat, key, content string) (string, error) {
		id, deliveredChat, err := createMessage(ctx, api, chat, key, "interactive", content)
		if err != nil || !messageID.MatchString(id) || deliveredChat != chat {
			return "", errors.New("the Feishu question create failed")
		}
		return id, nil
	}
}
