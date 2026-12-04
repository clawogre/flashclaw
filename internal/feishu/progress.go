package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"

	"flashclaw/internal/conversation"
)

const (
	progressPreparing = "正在准备对话"
	progressModel     = "正在生成答复"
	progressSaving    = "正在处理结果"
	progressDone      = "答复已发送"
	progressFailed    = "本轮未能完成"
	progressCanceled  = "本轮已取消"

	progressInterval = time.Second
	progressTimeout  = 3 * time.Second
)

type progressCards struct {
	create func(context.Context, string, string) (string, error)
	update func(context.Context, string, string) error
}

func (b bot) startProgress(ctx context.Context, sourceID string) (context.Context, func(string)) {
	if b.cards == nil {
		return ctx, func(string) {}
	}

	var latest atomic.Value
	latest.Store(progressPreparing)
	finished := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.runProgress(ctx, sourceID, func() string { return latest.Load().(string) }, finished)
	}()

	observed := conversation.WithTurnObserver(ctx, conversation.TurnObserver{
		Phase: func(phase conversation.TurnPhase) func() {
			if phase == conversation.TurnModel {
				latest.Store(progressModel)
				return func() { latest.Store(progressSaving) }
			}
			return func() {}
		},
	})
	return observed, func(status string) {
		finished <- status
		<-done
	}
}

func (b bot) runProgress(ctx context.Context, sourceID string, latest func() string, finished <-chan string) {
	if ctx.Err() != nil {
		return
	}
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	id, err := b.cards.create(request, sourceID, progressPreparing)
	cancel()
	if err != nil {
		b.logger.Warn("Feishu progress card creation failed")
		return
	}

	update := func(parent context.Context, status string) error {
		request, cancel := context.WithTimeout(parent, progressTimeout)
		defer cancel()
		return b.cards.update(request, id, status)
	}
	// A single worker owns the card. The observer only replaces the latest
	// phase, so a burst never adds work to a queue.
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	shown := progressPreparing
	for {
		var terminal string
		select {
		case terminal = <-finished:
		case <-ctx.Done():
			terminal = progressCanceled
			select {
			case terminal = <-finished:
			default:
			}
		case <-tick.C:
			if ctx.Err() != nil {
				continue
			}
			status := latest()
			if status == shown {
				continue
			}
			if err := update(ctx, status); err != nil && ctx.Err() == nil {
				b.logger.Warn("Feishu progress card update failed")
				return
			}
			shown = status
			tick.Reset(progressInterval)
			continue
		}
		// An already-created card gets one bounded chance to close on shutdown.
		if err := update(context.WithoutCancel(ctx), terminal); err != nil {
			b.logger.Warn("Feishu progress card close failed")
		}
		return
	}
}

func progressContent(status string) string {
	card := map[string]any{
		"config": map[string]bool{"update_multi": true},
		"elements": []map[string]any{{
			"tag": "div", "text": map[string]string{"tag": "plain_text", "content": status},
		}},
	}
	content, _ := json.Marshal(card)
	return string(content)
}

func newProgressCards(api *lark.Client) *progressCards {
	return &progressCards{
		create: func(ctx context.Context, sourceID, status string) (string, error) {
			return sendCard(ctx, api, sourceID, "", "progress:"+sourceID, progressContent(status))
		},
		update: func(ctx context.Context, id, status string) error {
			return updateCard(ctx, api, id, progressContent(status))
		},
	}
}

func questionSender(api *lark.Client) func(context.Context, incoming, int, string) (string, error) {
	return func(ctx context.Context, in incoming, number int, content string) (string, error) {
		return sendCard(ctx, api, in.id, in.chat, questionReplyKey(in.id, number), content)
	}
}

func sendCard(ctx context.Context, api *lark.Client, sourceID, chat, key, content string) (string, error) {
	resp, err := sendReply(ctx, api, sourceID, "interactive", key, content)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Data == nil ||
		!messageID.MatchString(value(resp.Data.MessageId)) || value(resp.Data.MessageId) == sourceID ||
		(chat != "" && value(resp.Data.ChatId) != chat) {
		return "", errors.New("the Feishu card reply failed")
	}
	return value(resp.Data.MessageId), nil
}

func updateCard(ctx context.Context, api *lark.Client, id, content string) error {
	if !messageID.MatchString(id) {
		return errors.New("the Feishu card message ID is invalid")
	}
	path := "/open-apis/im/v1/messages/" + id
	body := map[string]string{"content": content}
	for attempt := range 2 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Use the raw response so a text/plain 429 retains its status and headers.
		resp, err := api.Patch(ctx, path, body, larkcore.AccessTokenTypeTenant)
		if resp == nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			break
		}
		var result struct {
			Code *int `json:"code"`
		}
		hasCode := json.Unmarshal(resp.RawBody, &result) == nil && result.Code != nil
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && hasCode && *result.Code == 0 {
			return nil
		}
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(hasCode && (*result.Code == 230020 || *result.Code == 99991400))
		if attempt > 0 || !rateLimited {
			break
		}
		for _, header := range []string{"Retry-After", "X-RateLimit-Reset"} {
			hint := resp.Header.Get(header)
			if hint == "" {
				continue
			}
			seconds, err := strconv.Atoi(hint)
			if err != nil || seconds < 0 || seconds > 1 {
				return errors.New("the Feishu card retry exceeds its budget")
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("the Feishu card rate-limit retry was canceled")
		case <-time.After(progressInterval):
		}
	}
	return errors.New("the Feishu card update failed")
}
