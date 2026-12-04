package feishu

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/tools"
)

type questions struct {
	cfg    config.Feishu
	send   func(context.Context, incoming, int, string) (string, error)
	update func(context.Context, string, string) error
	logger *zap.Logger

	mu      sync.Mutex
	active  map[string]*question
	cleanup chan struct{}
}

type question struct {
	ctx     context.Context
	id      string
	message string
	spec    tools.TelegramQuestion
	click   chan int

	// Revision, selection and readiness are guarded by questions.mu.
	revision int
	selected uint8
	ready    bool
}

func newQuestions(cfg config.Feishu, send func(context.Context, incoming, int, string) (string, error),
	update func(context.Context, string, string) error, logger *zap.Logger) *questions {
	return &questions{cfg: cfg, send: send, update: update, logger: logger,
		active: make(map[string]*question), cleanup: make(chan struct{}, maxActiveChats)}
}

func questionReplyKey(source string, number int) string {
	return "question:" + source + ":" + strconv.Itoa(number)
}

// callback acknowledges in memory. Each displayed revision permits one action,
// so redelivery and queued clicks from an old card cannot change the selection.
func (qs *questions) callback(_ context.Context, evt *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	if qs.accept(evt) {
		return &callback.CardActionTriggerResponse{}, nil
	}
	return &callback.CardActionTriggerResponse{Toast: &callback.Toast{
		Type: "warning", Content: "此操作不可用，请查看当前提问卡。"}}, nil
}

func (qs *questions) accept(evt *callback.CardActionTriggerEvent) bool {
	if evt == nil || evt.EventV2Base == nil || evt.Schema != "2.0" || evt.EventV2Base.Header == nil ||
		evt.EventV2Base.Header.AppID != qs.cfg.AppID || evt.EventV2Base.Header.EventType != "card.action.trigger" ||
		evt.EventV2Base.Header.EventID == "" || evt.Event == nil {
		return false
	}
	e := evt.Event
	if e.Host != "im_message" || e.Operator == nil || e.Operator.OpenID == "" || e.Operator.OpenID != qs.cfg.UserOpenID ||
		e.Context == nil || e.Action == nil || e.Action.Tag != "button" {
		return false
	}
	id, _ := e.Action.Value["question"].(string)
	revision, _ := e.Action.Value["revision"].(string)
	action, _ := e.Action.Value["choice"].(string)
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[e.Context.OpenChatID]
	if q == nil || !q.ready || q.ctx.Err() != nil || q.message != e.Context.OpenMessageID ||
		q.id != id || strconv.Itoa(q.revision) != revision {
		return false
	}
	var choice int
	if action == "submit" {
		if q.spec.Mode != tools.QuestionMulti || q.selected == 0 {
			return false
		}
	} else {
		if len(action) != 1 || action[0] < '1' || int(action[0]-'0') > len(q.spec.Options) {
			return false
		}
		choice = int(action[0] - '0')
	}
	q.ready = false
	q.click <- choice // Capacity one and readiness allow at most one outstanding action.
	return true
}

func (qs *questions) ask(ctx context.Context, in incoming, number int, spec tools.TelegramQuestion) ([]int, error) {
	q := &question{ctx: ctx, id: rand.Text(), spec: spec, click: make(chan int, 1)}
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	id, err := qs.send(request, in, number, questionContent(q, 0, 0, ""))
	cancel()
	if err != nil {
		return nil, err
	}
	q.message = id
	qs.mu.Lock()
	qs.active[in.chat] = q
	q.ready = true
	qs.mu.Unlock()

	remove := func() {
		qs.mu.Lock()
		delete(qs.active, in.chat)
		qs.mu.Unlock()
	}

	var selected uint8
	for revision := 1; ; revision++ {
		var choice int
		select {
		case <-ctx.Done():
		case choice = <-q.click:
		}
		if ctx.Err() != nil {
			remove()
			qs.closeAsync(ctx, q, "提问已取消")
			return nil, ctx.Err()
		}
		if choice != 0 {
			selected ^= 1 << (choice - 1)
		}
		if choice == 0 || spec.Mode == tools.QuestionSingle {
			remove()
			if err := qs.edit(ctx, q, questionContent(q, revision, selected, "已提交")); err != nil {
				qs.logger.Warn("Feishu question result update failed")
				if ctx.Err() != nil {
					qs.closeAsync(ctx, q, "提问已取消")
					return nil, ctx.Err()
				}
			}
			var answer []int
			for i := range spec.Options {
				if selected&(1<<i) != 0 {
					answer = append(answer, i+1)
				}
			}
			return answer, nil
		}
		if err := qs.edit(ctx, q, questionContent(q, revision, selected, "")); err != nil {
			remove()
			qs.closeAsync(ctx, q, "提问已关闭")
			return nil, err
		}
		qs.mu.Lock()
		q.revision, q.selected, q.ready = revision, selected, true
		qs.mu.Unlock()
	}
}

func (qs *questions) edit(ctx context.Context, q *question, content string) error {
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	defer cancel()
	return qs.update(request, q.message, content)
}

func (qs *questions) closeAsync(ctx context.Context, q *question, status string) {
	select {
	case qs.cleanup <- struct{}{}:
		go func() {
			defer func() { <-qs.cleanup }()
			if qs.edit(context.WithoutCancel(ctx), q, questionContent(q, 0, 0, status)) != nil {
				qs.logger.Warn("Feishu question close failed")
			}
		}()
	default:
		qs.logger.Warn("Feishu question close skipped")
	}
}

func questionContent(q *question, revision int, selected uint8, status string) string {
	text := func(content string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": content}
	}
	var elements []map[string]any
	addText := func(content string) {
		elements = append(elements, map[string]any{"tag": "div", "text": text(content)})
	}
	addButton := func(label, choice string) {
		elements = append(elements, map[string]any{"tag": "action", "actions": []any{
			map[string]any{"tag": "button", "text": text(label), "behaviors": []any{
				map[string]any{"type": "callback", "value": map[string]string{
					"question": q.id, "revision": strconv.Itoa(revision), "choice": choice,
				}},
			}},
		}})
	}
	if status != "" {
		addText(q.spec.ClosedText(selected) + "\n\n" + status)
	} else {
		addText(q.spec.Text)
		for i, option := range q.spec.Options {
			label := option.Label()
			if selected&(1<<i) != 0 {
				label = "✓ " + label
			}
			choice := strconv.Itoa(i + 1)
			if utf8.RuneCountInString(label) > 100 {
				addText(choice + ". " + label)
				label = choice
				if selected&(1<<i) != 0 {
					label = "✓ " + label
				}
			}
			addButton(label, choice)
		}
		if q.spec.Mode == tools.QuestionMulti {
			addButton("提交", "submit")
		}
	}
	content, _ := json.Marshal(map[string]any{
		"config": map[string]bool{"update_multi": true}, "elements": elements,
	})
	return string(content)
}
