package feishu

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

const recentQuestionCards = 256

type questions struct {
	cfg       config.Feishu
	send      func(context.Context, incoming, int, string) (string, error)
	sendTimer func(context.Context, string, string, string) (string, error)
	update    func(context.Context, string, string) error
	logger    *zap.Logger

	mu         sync.Mutex
	active     map[string]*question
	cleanup    chan struct{}
	recent     [recentQuestionCards]admissionKey
	nextRecent int
}

type question struct {
	id             string
	message        string
	spec           tools.TelegramQuestion
	scope          sqlite.FeishuScope
	actions        chan questionAction
	requireMention bool

	// Callback and inbox routing check lifetimes under questions.mu without I/O.
	admissionErr func() error

	// Button revision, selection, readiness and final admission are guarded by questions.mu.
	revision int
	selected uint8
	ready    bool
	final    bool
}

type questionAction struct {
	choice int
	text   string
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

func validCardAction(cfg config.Feishu, evt *callback.CardActionTriggerEvent) bool {
	if evt == nil || evt.EventV2Base == nil || evt.Schema != "2.0" || evt.EventV2Base.Header == nil ||
		evt.EventV2Base.Header.AppID != cfg.AppID || evt.EventV2Base.Header.EventType != "card.action.trigger" ||
		evt.EventV2Base.Header.EventID == "" || evt.Event == nil {
		return false
	}
	e := evt.Event
	if e.Host != "im_message" || e.Operator == nil || e.Operator.OpenID == "" || e.Operator.OpenID != cfg.UserOpenID ||
		e.Context == nil || e.Action == nil || e.Action.Tag != "button" {
		return false
	}
	return true
}

func (qs *questions) accept(evt *callback.CardActionTriggerEvent) bool {
	if !validCardAction(qs.cfg, evt) {
		return false
	}
	e := evt.Event
	id, _ := e.Action.Value["question"].(string)
	revision, _ := e.Action.Value["revision"].(string)
	action, _ := e.Action.Value["choice"].(string)
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[e.Context.OpenChatID]
	if q == nil || !q.ready || q.admissionErr() != nil || q.message != e.Context.OpenMessageID ||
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
	q.final = choice == 0 || q.spec.Mode == tools.QuestionSingle
	q.actions <- questionAction{choice: choice}
	return true
}

// routeText runs after inbox deduplication. It also claims replies to closed
// cards in this scope so an expired answer cannot enter the ordinary queue.
func (qs *questions) routeText(scope sqlite.FeishuScope, parent, body string) bool {
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[scope.ChatID]
	if q == nil || q.scope != scope || q.message != parent {
		return slices.Contains(qs.recent[:], admissionKey{scope: scope, id: parent})
	}
	if !q.final && q.admissionErr() == nil {
		q.ready, q.final = false, true
		q.actions <- questionAction{text: body}
	}
	return true
}

func (qs *questions) ask(ctx context.Context, in incoming, number int, spec tools.TelegramQuestion) (tools.FeishuQuestionAnswer, error) {
	return qs.askCard(ctx, scopeFor(qs.cfg, in), spec, ctx.Err, nil, func(ctx context.Context, content string) (string, error) {
		return qs.send(ctx, in, number, content)
	})
}

func (qs *questions) askCard(ctx context.Context, scope sqlite.FeishuScope, spec tools.TelegramQuestion,
	admissionErr func() error, check func(context.Context) error,
	send func(context.Context, string) (string, error)) (tools.FeishuQuestionAnswer, error) {
	// A text answer can follow one multi-select toggle while its patch is in
	// flight. Final admission closes both paths before any subsequent patch.
	q := &question{admissionErr: admissionErr, id: generatedid.New(generatedid.Question), spec: spec, scope: scope, actions: make(chan questionAction, 2)}
	q.requireMention = scope.ChatKind == "group" && !slices.Contains(qs.cfg.GroupNoMentionChatIDs, scope.ChatID)
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	if check != nil {
		if err := check(request); err != nil {
			cancel()
			return tools.FeishuQuestionAnswer{}, err
		}
	}
	id, err := send(request, questionContent(q, 0, 0, ""))
	cancel()
	if err != nil {
		return tools.FeishuQuestionAnswer{}, err
	}
	q.message = id
	var recheck <-chan time.Time
	valid := admissionErr
	if check != nil {
		valid = func() error { return check(ctx) }
		if err := valid(); err != nil {
			qs.mu.Lock()
			qs.retire(q)
			qs.mu.Unlock()
			qs.closeAsync(ctx, q, "提问已取消")
			return tools.FeishuQuestionAnswer{}, err
		}
		// Recheck while idle as well as at handoff. Callbacks and inbox
		// routing remain in-memory and never take a database dependency.
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		recheck = ticker.C
	}
	qs.mu.Lock()
	qs.active[scope.ChatID] = q
	q.ready = true
	qs.mu.Unlock()

	var selected uint8
	revision := 1
	for {
		var action questionAction
		var invalid error
		select {
		case <-ctx.Done():
			invalid = valid()
		case <-recheck:
			if invalid = valid(); invalid == nil {
				continue
			}
		case action = <-q.actions:
			invalid = valid()
		}
		var toggleErr error
		if invalid == nil && action.choice != 0 {
			selected ^= 1 << (action.choice - 1)
			if spec.Mode == tools.QuestionMulti {
				toggleErr = qs.edit(ctx, q, questionContent(q, revision, selected, ""))
				if check != nil {
					invalid = valid()
				}
				if toggleErr == nil && invalid == nil {
					qs.mu.Lock()
					q.revision, q.selected, q.ready = revision, selected, !q.final
					qs.mu.Unlock()
					revision++
					continue
				}
			}
		}

		qs.mu.Lock()
		if toggleErr != nil && invalid == nil && q.admissionErr() == nil && q.final {
			// Buttons are disabled during the toggle patch, so final admission
			// guarantees a text action is already buffered.
			action = <-q.actions
			toggleErr = nil
		}
		qs.retire(q)
		qs.mu.Unlock()

		if invalid == nil {
			invalid = valid()
		}
		if invalid != nil {
			qs.closeAsync(ctx, q, "提问已取消")
			return tools.FeishuQuestionAnswer{}, invalid
		}
		if toggleErr != nil {
			qs.closeAsync(ctx, q, "提问已关闭")
			return tools.FeishuQuestionAnswer{}, toggleErr
		}

		status := "已提交"
		answer := tools.FeishuQuestionAnswer{Text: action.text}
		if action.text != "" {
			status = "已用文字作答"
			selected = 0
		} else {
			for i := range spec.Options {
				if selected&(1<<i) != 0 {
					answer.Selected = append(answer.Selected, i+1)
				}
			}
		}
		if err := qs.edit(ctx, q, questionContent(q, revision, selected, status)); err != nil {
			qs.logger.Warn("Feishu question result update failed")
		}
		if err := valid(); err != nil {
			qs.closeAsync(ctx, q, "提问已取消")
			return tools.FeishuQuestionAnswer{}, err
		}
		return answer, nil
	}
}

// retire is called with qs.mu held, including for a confirmed card that
// lost authorization before it could become active.
func (qs *questions) retire(q *question) {
	if qs.active[q.scope.ChatID] == q {
		delete(qs.active, q.scope.ChatID)
	}
	qs.recent[qs.nextRecent] = admissionKey{scope: q.scope, id: q.message}
	qs.nextRecent = (qs.nextRecent + 1) % len(qs.recent)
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
		hint := "也可以直接引用此卡片，用文字作答。"
		if q.requireMention {
			hint += "群聊中仍需 @ 机器人。"
		}
		addText(hint)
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
