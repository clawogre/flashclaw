package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

const (
	progressInterval = time.Second
	progressTimeout  = 3 * time.Second
)

type progressCards struct {
	create      func(context.Context, string, string) (string, error)
	update      func(context.Context, string, string) error
	createTimer func(context.Context, string, string, string) (string, error)
}

type progressHistory struct {
	mu              sync.Mutex
	lines           []string
	units           int
	summaries       int
	waitingForClaim bool
	receipt         conversation.RecoveryProgress
}

func (h *progressHistory) append(at time.Time, line string, summary bool) {
	if line == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waitingForClaim {
		return
	}
	if summary {
		if h.summaries == turnprogress.MaxSummaryLines {
			return
		}
		h.summaries++
	}
	h.lines, h.units = turnprogress.AppendVisible(h.lines, h.units, turnprogress.Timestamp(at, line))
}

func (h *progressHistory) appendTickers(at time.Time, events []conversation.TickerEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, event := range events {
		h.waitingForClaim = false
		h.lines, h.units = turnprogress.AppendVisible(h.lines, h.units, turnprogress.TickerEntry(at, event, event.Announced, true))
	}
}

func (h *progressHistory) snapshot() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.lines, "\n")
}

func (h *progressHistory) acknowledged() conversation.RecoveryProgress {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.receipt
}

func (b bot) startProgressHistory(ctx context.Context, sourceID string, history *progressHistory, timer bool) (context.Context, func(string), func() conversation.RecoveryProgress) {
	if b.cards == nil {
		return ctx, func(string) {}, func() conversation.RecoveryProgress { return conversation.RecoveryProgress{} }
	}

	workerCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.runProgress(workerCtx, sourceID, history, finished, timer)
	}()

	observed := turnprogress.Observe(ctx,
		func(text string) {
			history.append(time.Now(), turnprogress.SummaryEntry(text), true)
		},
		func(text string) {
			history.append(time.Now(), turnprogress.ToolRoundTextLine(text), false)
		},
		func(name, detail string) {
			history.append(time.Now(), turnprogress.ToolActivityLine(name, detail), false)
		},
		func(event conversation.CompactionProgress) {
			history.append(time.Now(), turnprogress.CompactionLine(event), false)
		},
	)
	return observed, func(reason string) {
			if ctx.Err() == nil {
				history.append(time.Now(), turnprogress.SilentCompletionLine(reason), false)
			}
		}, func() conversation.RecoveryProgress {
			close(finished)
			if !timer {
				defer cancel()
				<-done
				return history.acknowledged()
			}
			budget := turnprogress.FinishTimeout
			if deadline, ok := ctx.Deadline(); ok {
				// Leave time for the final send even if the card request stalls.
				budget = min(budget, time.Until(deadline)/2)
			}
			wait := time.NewTimer(budget)
			defer wait.Stop()
			select {
			case <-done:
			case <-ctx.Done():
			case <-wait.C:
			}
			// Stop timer writes before handing the last acknowledgment to the lane.
			cancel()
			return history.acknowledged()
		}
}

func (b bot) runProgress(ctx context.Context, sourceID string, history *progressHistory, finished <-chan struct{}, timer bool) {
	// Use one worker per turn. Reports only update the bounded history in memory.
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	var id, shown string
	publish := func(parent context.Context, content string) error {
		request, cancel := context.WithTimeout(parent, progressTimeout)
		defer cancel()
		if err := request.Err(); err != nil {
			return err
		}
		if id == "" {
			created, err := b.cards.create(request, sourceID, content)
			if err != nil {
				return err
			}
			id = created
		} else if err := b.cards.update(request, id, content); err != nil {
			return err
		}
		shown = content
		history.mu.Lock()
		history.receipt = conversation.RecoveryProgress{MessageID: id, Text: shown}
		history.mu.Unlock()
		return nil
	}

	for {
		finishing := true
		select {
		case <-finished:
		case <-ctx.Done():
		case <-tick.C:
			finishing = false
		}
		// Prefer the final snapshot to a refresh when both are ready.
		select {
		case <-finished:
			finishing = true
		default:
		}
		canceled := ctx.Err() != nil
		content := history.snapshot()
		if finishing || canceled {
			if content == "" || content == shown || canceled && (timer || id == "") {
				return
			}
			flushCtx := ctx
			if !timer {
				if conversation.IsShutdown(ctx) {
					return
				}
				flushCtx = context.WithoutCancel(ctx)
			}
			if err := publish(flushCtx, content); err != nil {
				b.logger.Warn("Feishu progress card flush failed")
			}
			return
		}
		if content == "" || content == shown {
			continue
		}

		if err := publish(ctx, content); err != nil {
			if id == "" || ctx.Err() == nil {
				b.logger.Warn("Feishu progress card refresh failed")
				return
			}
			// Let the final flush try any entries whose patch was interrupted.
			continue
		}
		tick.Reset(progressInterval)
	}
}

func progressContent(text string) string {
	card := map[string]any{
		"config": map[string]bool{"update_multi": true},
		"elements": []map[string]any{{
			"tag": "div", "text": map[string]string{"tag": "plain_text", "content": text},
		}},
	}
	content, _ := json.Marshal(card)
	return string(content)
}

func newProgressCards(api *lark.Client) *progressCards {
	return &progressCards{
		createTimer: func(ctx context.Context, chat, key, text string) (string, error) {
			id, deliveredChat, err := createMessage(ctx, api, chat, key, "interactive", progressContent(text))
			if err != nil || !messageID.MatchString(id) || deliveredChat != chat {
				return "", errors.New("the Feishu timer card create failed")
			}
			return id, nil
		},
		create: func(ctx context.Context, sourceID, text string) (string, error) {
			return sendCard(ctx, api, sourceID, "", "progress:"+sourceID, progressContent(text))
		},
		update: func(ctx context.Context, id, text string) error {
			return updateCard(ctx, api, id, progressContent(text))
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

func (b bot) timerProgressCards(mapping feishuMapping, turnID string) *progressCards {
	if b.cards == nil || b.cards.createTimer == nil {
		return nil
	}
	scope := mapping.Scope
	return &progressCards{
		create: func(ctx context.Context, _, content string) (string, error) {
			if _, err := b.bindTickers(ctx, mapping.Key, scope); err != nil {
				return "", err
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return b.cards.createTimer(ctx, scope.ChatID, "timer-progress:"+turnID, content)
		},
		update: func(ctx context.Context, id, content string) error {
			if ctx.Err() != nil || !b.matchesAuthorizedScope(ctx, mapping.Key, scope) {
				return errors.New("timer progress can no longer be delivered")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			return b.cards.update(ctx, id, content)
		},
	}
}
