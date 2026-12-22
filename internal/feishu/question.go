package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
)

type questions struct {
	cfg        config.Feishu
	send       func(context.Context, incoming, int, string, string) (string, error)
	sendDirect func(context.Context, string, string, string, string) (string, error)
	update     func(context.Context, string, string) error
	logger     *zap.Logger

	mu     sync.Mutex
	active map[string]*question
}

type question struct {
	id, message string
	spec        tools.TelegramQuestion
	scope       feishuScope

	// Guarded by questions.mu. Card edits run in the chat lane.
	revision     int
	selected     uint8
	pending      bool
	textAdmitted bool
}

type questionClick struct {
	question *question
	choice   uint8 // Zero means submit.
}

func (click *questionClick) submits() bool {
	return click != nil && (click.choice == 0 || click.question.spec.Mode == tools.QuestionSingle)
}

func newQuestions(cfg config.Feishu, send func(context.Context, incoming, int, string, string) (string, error),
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
	// The SDK callback context does not carry the service file logger.
	logCtx := servicelog.InheritLogger(ctx, inbox.ctx)
	e := evt.Event
	id, _ := e.Action.Value["question"].(string)
	revision, _ := e.Action.Value["revision"].(string)
	action, _ := e.Action.Value["choice"].(string)
	chatID, messageID, eventID := e.Context.OpenChatID, e.Context.OpenMessageID, evt.EventV2Base.Header.EventID
	questionID, reason, at := qs.admitClick(ctx, inbox, chatID, messageID, id, revision, action)
	outcome := "queued"
	if reason != "" {
		outcome = "ignored"
	}
	servicelog.Debug(logCtx, "Feishu question click admission", zap.String("event_id", eventID),
		zap.String("chat_id", chatID), zap.String("message_id", messageID), zap.String("question_id", questionID),
		zap.String("outcome", outcome), zap.String("reason", reason), zap.Time("event_at", at))
	return reason == ""
}

func (qs *questions) admitClick(ctx context.Context, inbox *inbox, chatID, messageID, id, revision, action string) (string, string, time.Time) {
	inbox.mu.Lock()
	defer inbox.mu.Unlock()
	if ctx.Err() != nil || inbox.ctx.Err() != nil {
		return "", "context_ended", time.Now()
	}
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[chatID]
	var reason string
	switch {
	case q == nil:
		reason = "no_active_question"
	case q.message != messageID || q.id != id:
		reason = "card_mismatch"
	case q.textAdmitted:
		reason = "input_already_admitted"
	case q.pending:
		reason = "click_pending"
	case strconv.Itoa(q.revision) != revision:
		reason = "stale_revision"
	case !allowsScope(inbox.cfg, q.scope):
		reason = "scope_not_allowed"
	case inbox.full(inbox.lanes[q.scope]):
		reason = "queue_full"
	}
	if reason != "" {
		var questionID string
		if q != nil && q.message == messageID && q.id == id {
			questionID = q.id
		}
		return questionID, reason, time.Now()
	}
	choice := tools.QuestionChoice(action, len(q.spec.Options))
	if choice == 0 && (action != "submit" || q.spec.Mode != tools.QuestionMulti || q.selected == 0) {
		return q.id, "invalid_choice", time.Now()
	}
	// The operator and receipt above authorize an input in the card's own scope.
	in := incoming{chat: q.scope.ChatID, id: q.message, group: q.scope.ChatKind == "group",
		privateAuthorized: q.scope.ChatKind == "p2p", questionClick: &questionClick{question: q, choice: choice}}
	q.pending = true
	inbox.enqueue(q.scope, laneWork{message: in})
	return q.id, "", time.Now()
}

// route applies callbacks on the chat lane after earlier input and delivery.
func (qs *questions) route(ctx context.Context, scope feishuScope, in *incoming) bool {
	click := in.questionClick
	if click == nil {
		return true
	}
	qs.mu.Lock()
	q := qs.active[scope.ChatID]
	if q != click.question || q.scope != scope {
		qs.mu.Unlock()
		return false
	}
	selected := click.choice
	if !click.submits() {
		revision, next := q.revision+1, q.selected^selected
		qs.mu.Unlock()
		err := qs.edit(ctx, q, questionContent(q, revision, next, false))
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
	delete(qs.active, scope.ChatID)
	qs.mu.Unlock()
	in.text = tools.QuestionSelection("Feishu", selected, len(q.spec.Options))
	in.questionContext = q.spec.HistoryText()
	qs.renderClosed(ctx, q, selected)
	return true
}

func (qs *questions) isActiveCard(scope feishuScope, id string) bool {
	if qs == nil || id == "" {
		return false
	}
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[scope.ChatID]
	return q != nil && q.scope == scope && q.message == id
}

// Fence new clicks as soon as the queue accepts text. An earlier accepted
// click still runs in order; editing the card never blocks message admission.
func (qs *questions) noteInput(scope feishuScope, in incoming) {
	if qs == nil || (!in.group && !in.privateAuthorized) {
		return
	}
	text := in.command == "" && in.text != "" && in.questionClick == nil && in.postNotice == "" && !in.image && in.extended == nil && !in.directFile()
	if !text && in.command != chatcommands.New {
		return
	}
	qs.mu.Lock()
	defer qs.mu.Unlock()
	if q := qs.active[scope.ChatID]; q != nil && q.scope == scope {
		q.textAdmitted = true
	}
}

// separateText keeps text that closes an active question out of follow-ups.
func (qs *questions) separateText(scope feishuScope, in incoming) bool {
	if !in.followUpText() {
		return false
	}
	qs.mu.Lock()
	defer qs.mu.Unlock()
	q := qs.active[scope.ChatID]
	return q != nil && q.scope == scope
}

func (qs *questions) ask(ctx context.Context, in incoming, number int, spec tools.TelegramQuestion) error {
	return qs.askCard(ctx, scopeFor(qs.cfg, in), spec, func(ctx context.Context, post, card string) (string, error) {
		if in.questionClick != nil {
			return qs.sendDirect(ctx, in.chat, questionReplyKey(in.id, number), post, card)
		}
		return qs.send(ctx, in, number, post, card)
	})
}

func (qs *questions) askCard(ctx context.Context, scope feishuScope, spec tools.TelegramQuestion,
	send func(context.Context, string, string) (string, error)) error {
	q := &question{id: generatedid.New(generatedid.Question), spec: spec, scope: scope}
	q.logReceipt(ctx, "send", "attempted", "")
	id, err := send(context.WithValue(ctx, questionDeliveryIDKey{}, q.id), questionPost(spec), questionContent(q, 0, 0, false))
	if err != nil {
		q.logReceipt(ctx, "send", "unconfirmed", id)
		return err
	}
	if !messageID.MatchString(id) {
		q.logReceipt(ctx, "send", "invalid_message_id", id)
		return errors.New("the Feishu question card has no confirmed message ID")
	}
	q.logReceipt(ctx, "send", "acknowledged", id)
	q.message = id
	qs.mu.Lock()
	old := qs.active[scope.ChatID]
	qs.active[scope.ChatID] = q
	qs.mu.Unlock()
	qs.renderClosed(ctx, old, 0)
	return nil
}

func (qs *questions) close(ctx context.Context, scope feishuScope) {
	qs.mu.Lock()
	q := qs.active[scope.ChatID]
	if q != nil && q.scope == scope {
		delete(qs.active, scope.ChatID)
	} else {
		q = nil
	}
	qs.mu.Unlock()
	qs.renderClosed(ctx, q, 0)
}

func (q *question) logReceipt(ctx context.Context, operation, outcome, id string, details ...zap.Field) {
	fields := []zap.Field{zap.String("question_id", q.id), zap.String("chat_id", q.scope.ChatID),
		zap.String("message_id", id), zap.String("operation", operation), zap.String("outcome", outcome)}
	servicelog.Debug(ctx, "Feishu question card", append(fields, details...)...)
}

func (qs *questions) edit(ctx context.Context, q *question, content string) error {
	request, cancel := context.WithTimeout(ctx, progressTimeout)
	defer cancel()
	q.logReceipt(ctx, "edit", "attempted", q.message)
	request = withCardPatchObserver(request, func(attempt int, outcome string, status int, apiCode *int) {
		q.logReceipt(ctx, "edit_patch", outcome, q.message, cardPatchFields(attempt, status, apiCode)...)
	})
	err := qs.update(request, q.message, content)
	outcome := "acknowledged"
	if err != nil {
		outcome = "unconfirmed"
	}
	q.logReceipt(ctx, "edit", outcome, q.message)
	return err
}

func (qs *questions) renderClosed(ctx context.Context, q *question, selected uint8) {
	if q != nil && qs.edit(context.WithoutCancel(ctx), q, questionContent(q, 0, selected, true)) != nil {
		qs.logger.Warn("Feishu question close failed")
	}
}

// The button label limit is 100 characters, not grapheme clusters. Preserve
// the full text of any exceptionally long option in the post, using a number
// on its button just as the old card did.
func numberedQuestionButton(spec tools.TelegramQuestion, label string) bool {
	if spec.Mode == tools.QuestionMulti {
		label = "✓ " + label
	}
	return utf8.RuneCountInString(label) > 100
}

func questionPost(spec tools.TelegramQuestion) string {
	paragraphs := [][]outboundPostNode{{{Tag: "md", Text: literalPostMarkdown(spec.Text)}}}
	for i, option := range spec.Options {
		if label := option.Label(); numberedQuestionButton(spec, label) {
			paragraphs = append(paragraphs, []outboundPostNode{{Tag: "text", Text: strconv.Itoa(i+1) + ". " + label}})
		}
	}
	return encodePost(paragraphs)
}

var questionLabelEscapes = strings.NewReplacer(
	`\`, `\\`, "&", "&amp;", "<", "&lt;", ">", "&gt;",
	"*", `\*`, "_", `\_`, "~", `\~`, "[", `\[`, "]", `\]`, "`", "\\`",
)

func questionContent(q *question, revision int, selected uint8, closed bool) string {
	var elements []map[string]any
	addButton := func(label, choice string) {
		elements = append(elements, map[string]any{
			"tag": "button", "text": map[string]string{"tag": "plain_text", "content": label},
			"behaviors": []any{map[string]any{
				"type": "callback", "value": map[string]string{
					"question": q.id, "revision": strconv.Itoa(revision), "choice": choice,
				},
			}},
		})
	}
	if closed {
		lines := make([]string, 0, len(q.spec.Options))
		for i, option := range q.spec.Options {
			label := questionLabelEscapes.Replace(option.Label())
			if selected&(1<<i) == 0 {
				label = "~~" + label + "~~"
			}
			lines = append(lines, tools.ClosedOptionPrefix(i, selected)+label)
		}
		elements = append(elements, map[string]any{"tag": "markdown", "content": strings.Join(lines, "<br />")})
	} else {
		for i, option := range q.spec.Options {
			label := option.Label()
			if numberedQuestionButton(q.spec, label) {
				label = strconv.Itoa(i + 1)
			}
			if selected&(1<<i) != 0 {
				label = "✓ " + label
			}
			addButton(label, strconv.Itoa(i+1))
		}
		if q.spec.Mode == tools.QuestionMulti {
			addButton("提交", "submit")
		}
	}
	content, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"config": map[string]bool{"update_multi": true},
		"body":   map[string]any{"elements": elements},
	})
	return string(content)
}
