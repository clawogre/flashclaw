package feishu

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"

	lark "github.com/larksuite/oapi-sdk-go/v3"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

var errTimerQuestionUnavailable = errors.New("the Feishu timer question is unavailable")

func (b bot) withTimerQuestion(turnCtx context.Context, mapping sqlite.FeishuMapping, claimedID func() int64) context.Context {
	qs := b.questions
	if qs == nil || qs.sendTimer == nil {
		return turnCtx
	}
	scope, key := mapping.Scope, mapping.Key
	generation, generationErr := b.shellGeneration(turnCtx, key)
	var number atomic.Int64
	return tools.WithFeishuQuestion(turnCtx, func(toolCtx context.Context, spec tools.TelegramQuestion) (tools.FeishuQuestionAnswer, error) {
		id := claimedID()
		if id <= 0 || generationErr != nil {
			return tools.FeishuQuestionAnswer{}, errTimerQuestionUnavailable
		}
		contextErr := func(ctx context.Context) error {
			if err := turnCtx.Err(); err != nil {
				return err
			}
			return ctx.Err()
		}
		check := func(ctx context.Context) error {
			if err := contextErr(ctx); err != nil {
				return err
			}
			// Apply the same private-chat and group rules as inbound routing.
			allowed := b.authorizesTimerQuestion(ctx, key, scope) && allowsScope(qs.cfg, scope) &&
				b.matchesAuthorizedScope(ctx, key, scope)
			// The mapping read can fail because this turn expired while reading it.
			if err := contextErr(ctx); err != nil {
				return err
			}
			if !allowed {
				return errTimerQuestionUnavailable
			}
			current, err := b.shellGeneration(ctx, key)
			if canceled := contextErr(ctx); canceled != nil {
				return canceled
			}
			if err != nil || current != generation || !b.authorizesTimerQuestion(ctx, key, scope) {
				return errTimerQuestionUnavailable
			}
			return nil
		}
		// The worker lifetime also bounds the question if the model supplies a
		// context with a longer lifetime.
		questionCtx, cancel := context.WithCancel(toolCtx)
		defer cancel()
		stop := context.AfterFunc(turnCtx, cancel)
		defer stop()
		sendKey := "question\x00" + tickerPostKey(mapping, id) + "\x00" + strconv.FormatInt(number.Add(1), 10)
		// Do not wait for AfterFunc to run before rejecting a reply to an
		// expired timer turn. Admission reads both lifetimes synchronously.
		admissionErr := func() error { return contextErr(questionCtx) }
		return qs.askCard(questionCtx, scope, spec, admissionErr, check, func(ctx context.Context, content string) (string, error) {
			return qs.sendTimer(ctx, scope.ChatID, sendKey, content)
		})
	})
}

func timerQuestionSender(api *lark.Client) func(context.Context, string, string, string) (string, error) {
	return func(ctx context.Context, chat, key, content string) (string, error) {
		id, deliveredChat, err := createMessage(ctx, api, chat, key, "interactive", content)
		if err != nil || !messageID.MatchString(id) || deliveredChat != chat {
			return "", errors.New("the Feishu timer question create failed")
		}
		return id, nil
	}
}

func (b bot) shellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	if b.scoped != nil {
		return b.scoped.History.ShellGeneration(ctx, key)
	}
	return b.history.writer.ShellGeneration(ctx, key)
}

func (b bot) authorizesTimerQuestion(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) bool {
	if b.scoped != nil {
		return b.matchesAuthorizedScope(ctx, key, scope)
	}
	return b.history.authorizeShellScope(ctx, scope)
}
