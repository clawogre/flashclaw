package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"go.uber.org/zap"

	"flashclaw/internal/config"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/tools"
)

const recentQuestionCards = 256

type questions struct {
	cfg        config.Feishu
	send       func(context.Context, incoming, int, string) (string, error)
	sendDirect func(context.Context, string, string, string) (string, error)
	update     func(context.Context, string, string) error
	logger     *zap.Logger

	mu         sync.Mutex
	active     map[string]*question
	recent     [recentQuestionCards]string
	nextRecent int
}

type question struct {
	id, message    string
	spec           tools.TelegramQuestion
	scope          feishuScope
	requireMention bool

	// Guarded by questions.mu. Card edits run in the chat lane.
	revision int
	selected uint8
	pending  bool
}

type questionClick struct {
	question *question
	choice   uint8 // Zero means submit.
}

func (click *questionClick) submits() bool {
	return click != nil && (click.choice == 0 || click.question.spec.Mode == tools.QuestionSingle)
}

func newQuestions(cfg config.Feishu, send func(context.Context, incoming, int, string) (string, error),
	update func(context.Context, string, string) error, logger *zap.Logger) *questions {
	return &questions{cfg: cfg, send: send, update: update, logger: logger, active: make(map[string]*question)}
}

func questionReplyKey(source string, number int) string {
	return "question:" + source + ":" + strconv.Itoa(number)
}

func (qs *questions) callback(ctx context.Context, inbox *inbox, evt *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	if qs != nil && qs.accept(ctx, inbox, evt) {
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

// accept reserves one action per displayed revision and queues it without I/O.
func (qs *questions) accept(ctx context.Context, inbox *inbox, evt *callback.CardActionTriggerEvent) bool {
	if !validCardAction(qs.cfg, evt) {
		return false
	}
	e := evt.Event
	id, _ := e.Action.Value["question"].(string)
	revision, _ := e.Action.Value["revision"].(string)
	action, _ := e.Action.Value["choice"].(string)
	inbox.mu.Lock()
	defer inbox.mu.Unlock()
	if ctx.Err() != nil || inbox.ctx.Err() != nil {
		return false
	}
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[e.Context.OpenChatID]
	if q == nil || q.pending || q.message != e.Context.OpenMessageID ||
		q.id != id || strconv.Itoa(q.revision) != revision ||
		!allowsScope(inbox.cfg, q.scope) || inbox.full(inbox.lanes[q.scope]) {
		return false
	}
	choice := tools.QuestionChoice(action, len(q.spec.Options))
	if choice == 0 && (action != "submit" || q.spec.Mode != tools.QuestionMulti || q.selected == 0) {
		return false
	}
	// The operator and receipt above authorize an input in the card's own scope.
	in := incoming{chat: q.scope.ChatID, id: q.message, group: q.scope.ChatKind == "group",
		privateAuthorized: q.scope.ChatKind == "p2p", questionClick: &questionClick{question: q, choice: choice}}
	q.pending = true
	inbox.enqueue(q.scope, laneWork{message: in})
	return true
}

// route runs on the chat lane so earlier input, reset, and delivery take effect
// before resolving a quote or queued callback.
func (qs *questions) route(ctx context.Context, scope feishuScope, in *incoming) bool {
	qs.mu.Lock()
	q := qs.active[scope.ChatID]
	click := in.questionClick
	var selected uint8
	status := "已用文字作答"
	if click != nil {
		if q != click.question || q.scope != scope {
			qs.mu.Unlock()
			return false
		}
		selected = click.choice
		if !click.submits() {
			revision, next := q.revision+1, q.selected^selected
			qs.mu.Unlock()
			err := qs.edit(ctx, q, questionContent(q, revision, next, ""))
			qs.mu.Lock()
			if err == nil {
				q.revision, q.selected = revision, next
			}
			q.pending = false
			qs.mu.Unlock()
			if err != nil {
				qs.logger.Warn("Feishu question selection update failed")
			}
			return false
		}
		if selected == 0 {
			selected = q.selected
		}
		in.text = tools.QuestionSelection("Feishu", selected, len(q.spec.Options))
		status = "已提交"
	} else {
		if in.text == "" || q == nil || q.scope != scope || q.message != in.questionParent {
			known := qs.knowsCard(in.questionParent)
			qs.mu.Unlock()
			return !known
		}
	}
	qs.retire(q)
	qs.mu.Unlock()
	in.questionContext = q.spec.HistoryText()
	in.questionParent = ""
	in.fileParent = ""
	qs.renderClosed(ctx, q, selected, status)
	return true
}

// knowsCard runs with qs.mu held. A known card from another chat cannot be
// answered here. The recent index only needs IDs because Feishu IDs are global.
func (qs *questions) knowsCard(id string) bool {
	if id == "" {
		return false
	}
	if slices.Contains(qs.recent[:], id) {
		return true
	}
	for _, q := range qs.active {
		if q.message == id {
			return true
		}
	}
	return false
}

// separateText keeps known card quotes ahead of file lookup and keeps ordinary
// text that would close an active question out of follow-ups.
func (qs *questions) separateText(scope feishuScope, in incoming) bool {
	if in.command != "" {
		return false
	}
	qs.mu.Lock()
	defer qs.mu.Unlock()
	return qs.knowsCard(in.questionParent) || (in.followUpText() && qs.active[scope.ChatID] != nil)
}

func (qs *questions) ask(ctx context.Context, in incoming, number int, spec tools.TelegramQuestion) error {
	return qs.askCard(ctx, scopeFor(qs.cfg, in), spec, func(ctx context.Context, content string) (string, error) {
		if in.questionClick != nil {
			return qs.sendDirect(ctx, in.chat, questionReplyKey(in.id, number), content)
		}
		return qs.send(ctx, in, number, content)
	})
}

func (qs *questions) askCard(ctx context.Context, scope feishuScope, spec tools.TelegramQuestion,
	send func(context.Context, string) (string, error)) error {
	q := &question{id: generatedid.New(generatedid.Question), spec: spec, scope: scope}
	q.requireMention = scope.ChatKind == "group" && !slices.Contains(qs.cfg.GroupNoMentionChatIDs, scope.ChatID)
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	id, err := send(request, questionContent(q, 0, 0, ""))
	cancel()
	if err != nil {
		return err
	}
	if !messageID.MatchString(id) {
		return errors.New("the Feishu question card has no confirmed message ID")
	}
	q.message = id
	qs.mu.Lock()
	old := qs.active[scope.ChatID]
	if old != nil {
		qs.retire(old)
	}
	qs.active[scope.ChatID] = q
	qs.mu.Unlock()
	qs.renderClosed(ctx, old, 0, "提问已关闭")
	return nil
}

func (qs *questions) close(ctx context.Context, scope feishuScope) {
	qs.mu.Lock()
	q := qs.active[scope.ChatID]
	if q != nil && q.scope == scope {
		qs.retire(q)
	} else {
		q = nil
	}
	qs.mu.Unlock()
	qs.renderClosed(ctx, q, 0, "提问已关闭")
}

// retire is called with qs.mu held.
func (qs *questions) retire(q *question) {
	delete(qs.active, q.scope.ChatID)
	qs.recent[qs.nextRecent] = q.message
	qs.nextRecent = (qs.nextRecent + 1) % len(qs.recent)
}

func (qs *questions) edit(ctx context.Context, q *question, content string) error {
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	defer cancel()
	return qs.update(request, q.message, content)
}

func (qs *questions) renderClosed(ctx context.Context, q *question, selected uint8, status string) {
	if q != nil && qs.edit(context.WithoutCancel(ctx), q, questionContent(q, 0, selected, status)) != nil {
		qs.logger.Warn("Feishu question close failed")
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
		hint := "也可以直接引用此卡片，用文字作答。直接发送新消息将开启新一轮并关闭此卡。"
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
