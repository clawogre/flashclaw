package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const (
	questionCallbackPrefix = "fcq:"
	questionReplyHint      = "也可直接回复此消息。"
	questionEditTimeout    = 2 * time.Second
	callbackAckTimeout     = 2 * time.Second
	maxCallbackAcks        = 16
)

// pendingQuestion is owned by its topic worker. Up to eight options fit in selected.
type pendingQuestion struct {
	key       conversation.Key
	messageID int
	id        string
	prompt    string
	history   string
	options   []string
	multi     bool
	selected  uint8
}

func newPendingQuestion(k conversation.Key, spec tools.TelegramQuestion) *pendingQuestion {
	var text strings.Builder
	text.WriteString(spec.Text)
	text.WriteByte('\n')
	for i, label := range spec.Options {
		fmt.Fprintf(&text, "\n%d. %s", i+1, label)
	}
	return &pendingQuestion{
		key: k, id: rand.Text(), prompt: spec.Text, history: text.String(),
		options: spec.Options, multi: spec.Mode == tools.QuestionMulti,
	}
}

func (q *pendingQuestion) submitAction() string {
	// Bind submit to the selections displayed on that keyboard. An old
	// keyboard (including after an uncertain edit) cannot submit other choices.
	return "s" + strconv.Itoa(int(q.selected))
}

func (q *pendingQuestion) keyboard() models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0, len(q.options)+1)
	prefix := questionCallbackPrefix + q.id + ":"
	for i, label := range q.options {
		if q.selected&(1<<i) != 0 {
			label = "✓ " + label
		}
		rows = append(rows, []models.InlineKeyboardButton{{Text: label, CallbackData: prefix + strconv.Itoa(i+1)}})
	}
	if q.multi {
		rows = append(rows, []models.InlineKeyboardButton{{Text: "提交", CallbackData: prefix + q.submitAction()}})
	}
	return models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func (q *pendingQuestion) send(ctx context.Context, b *bot.Bot) error {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return err
	}
	m, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:             q.key.ChatID,
		MessageThreadID:    q.key.ThreadID,
		Text:               q.prompt,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
		ReplyMarkup:        q.keyboard(),
	})
	noteBotMessage(ctx, m, err)
	noteTelegramThrottle(ctx, err)
	if err != nil {
		return err
	}
	if m == nil || m.ID <= 0 || messageKey(m) != q.key {
		return errors.New("Telegram did not confirm the question message")
	}
	q.messageID = m.ID
	return nil
}

func (q *pendingQuestion) editKeyboard(ctx context.Context, b *bot.Bot, markup models.InlineKeyboardMarkup, logger *zap.Logger) bool {
	editCtx, cancel := context.WithTimeout(ctx, questionEditTimeout)
	defer cancel()
	if err := paceTelegramMessage(editCtx, true); err != nil {
		return false
	}
	m, err := b.EditMessageReplyMarkup(editCtx, &bot.EditMessageReplyMarkupParams{
		ChatID: q.key.ChatID, MessageID: q.messageID, ReplyMarkup: markup,
	})
	noteTelegramThrottle(ctx, err)
	confirmed := err == nil && m != nil && m.ID == q.messageID && messageKey(m) == q.key
	if !confirmed && ctx.Err() == nil {
		logger.Warn("Telegram question keyboard edit failed", zap.String("outcome", telegramRequestOutcome(err, false, "edited")))
	}
	return confirmed
}

func (q *pendingQuestion) close(ctx context.Context, b *bot.Bot, selected uint8, logger *zap.Logger) {
	if q == nil {
		return
	}
	editCtx, cancel := context.WithTimeout(ctx, questionEditTimeout)
	defer cancel()
	if err := paceTelegramMessage(editCtx, true); err != nil {
		return
	}
	text, entities := q.result(selected)
	m, err := b.EditMessageText(editCtx, &bot.EditMessageTextParams{
		ChatID: q.key.ChatID, MessageID: q.messageID, Text: text, Entities: entities,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
		ReplyMarkup:        models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}},
	})
	noteTelegramThrottle(ctx, err)
	if ctx.Err() == nil && (err != nil || m == nil || m.ID != q.messageID || messageKey(m) != q.key) {
		logger.Warn("Telegram question result edit failed", zap.String("outcome", telegramRequestOutcome(err, false, "edited")))
	}
}

func (q *pendingQuestion) result(selected uint8) (string, []models.MessageEntity) {
	var text strings.Builder
	text.WriteString(q.prompt)
	text.WriteByte('\n')
	offset := utf16Length(q.prompt) + 1
	entities := make([]models.MessageEntity, 0, 2*len(q.options))
	for i, label := range q.options {
		text.WriteByte('\n')
		offset++
		checked := selected&(1<<i) != 0
		if checked {
			const check = "✅ "
			text.WriteString(check)
			offset += utf16Length(check)
		}
		line := fmt.Sprintf("%d. %s", i+1, label)
		length := utf16Length(line)
		text.WriteString(line)
		entity := models.MessageEntity{Type: models.MessageEntityTypeItalic, Offset: offset, Length: length}
		entities = append(entities, entity)
		if !checked {
			entity.Type = models.MessageEntityTypeStrikethrough
			entities = append(entities, entity)
		}
		offset += length
	}
	return text.String(), entities
}

func utf16Length(text string) int {
	length := 0
	for _, r := range text {
		length += utf16.RuneLen(r)
	}
	return length
}

type questionCallback struct {
	messageID int
	id        string
	action    string
}

func routeQuestionCallback(q *models.CallbackQuery, chatID, userID int64) (conversation.Key, questionCallback, bool) {
	m := q.Message.Message
	if q.From.ID != userID || q.From.IsBot || q.InlineMessageID != "" || q.GameShortName != "" ||
		q.Message.Type != models.MaybeInaccessibleMessageTypeMessage || m == nil || m.Date == 0 || m.Chat.ID != chatID || m.ID <= 0 {
		return conversation.Key{}, questionCallback{}, false
	}
	data, ok := strings.CutPrefix(q.Data, questionCallbackPrefix)
	id, action, hasAction := strings.Cut(data, ":")
	if !ok || len(q.Data) > 64 || id == "" || !hasAction || action == "" {
		return conversation.Key{}, questionCallback{}, false
	}
	return messageKey(m), questionCallback{messageID: m.ID, id: id, action: action}, true
}

func answerQuestionCallback(ctx context.Context, b *bot.Bot, id string, logger *zap.Logger) {
	ackCtx, cancel := context.WithTimeout(ctx, callbackAckTimeout)
	defer cancel()
	ok, err := b.AnswerCallbackQuery(ackCtx, &bot.AnswerCallbackQueryParams{CallbackQueryID: id})
	noteTelegramThrottle(ctx, err)
	if ctx.Err() == nil && (err != nil || !ok) {
		logger.Warn("Telegram callback acknowledgment failed", zap.String("outcome", telegramRequestOutcome(err, ok, "acknowledged")))
	}
}

// click uses only the validated action and the question state held by this worker.
func (q *pendingQuestion) click(ctx context.Context, b *bot.Bot, c questionCallback, logger *zap.Logger) uint8 {
	if q == nil || c.messageID != q.messageID || c.id != q.id {
		return 0
	}
	if q.multi && c.action == q.submitAction() {
		return q.selected
	}
	if len(c.action) != 1 || c.action[0] < '1' || int(c.action[0]-'1') >= len(q.options) {
		return 0
	}
	choice := uint8(1 << (c.action[0] - '1'))
	if !q.multi {
		return choice
	}
	next := *q
	next.selected ^= choice
	if next.editKeyboard(ctx, b, next.keyboard(), logger) {
		q.selected = next.selected
	}
	return 0
}

func selectedOptions(mask uint8, count int) string {
	var picks []string
	for i := range count {
		if mask&(1<<i) != 0 {
			picks = append(picks, strconv.Itoa(i+1))
		}
	}
	return "通过 Telegram 按钮选择了第 " + strings.Join(picks, "、") + " 项。"
}

type questionTarget struct {
	key       conversation.Key
	messageID int
	marked    bool
}

func (r questionTarget) matches(q *pendingQuestion) bool {
	return q != nil && r.key == q.key && r.messageID == q.messageID
}

func questionReplyTarget(m *models.Message, botID int64, issued *questionMessages) questionTarget {
	if botID <= 0 {
		return questionTarget{}
	}
	if r := m.ReplyToMessage; r != nil && r.ID > 0 && r.From != nil && r.From.ID == botID && r.From.IsBot && r.SenderChat == nil {
		marked := r.Chat.ID == m.Chat.ID && issued.contains(questionMessageKey{chatID: r.Chat.ID, messageID: r.ID}) || isQuestionMessage(r)
		return questionTarget{key: messageKey(r), messageID: r.ID, marked: marked}
	}
	// Telegram reports cross-topic replies as ExternalReply. A known question
	// there is identifiable but cannot be answered from this topic.
	if r := m.ExternalReply; r != nil && r.Chat != nil && r.Chat.ID == m.Chat.ID &&
		r.Origin.MessageOriginUser != nil && r.Origin.MessageOriginUser.SenderUser.ID == botID && issued.contains(questionMessageKey{chatID: r.Chat.ID, messageID: r.MessageID}) {
		return questionTarget{marked: true}
	}
	return questionTarget{}
}

func isQuestionMessage(m *models.Message) bool {
	if m.ReplyMarkup != nil {
		for _, row := range m.ReplyMarkup.InlineKeyboard {
			if slices.ContainsFunc(row, func(button models.InlineKeyboardButton) bool {
				return strings.HasPrefix(button.CallbackData, questionCallbackPrefix)
			}) {
				return true
			}
		}
	}
	// This entity survives keyboard edits and lets us recognize same-topic
	// replies to old questions after restart without storing their interaction state.
	if !strings.HasSuffix(m.Text, "\n\n"+questionReplyHint) {
		return false
	}
	want := questionHintEntity(m.Text)
	return slices.ContainsFunc(m.Entities, func(e models.MessageEntity) bool {
		return e.Type == want.Type && e.Offset == want.Offset && e.Length == want.Length
	})
}

func questionHintEntity(text string) models.MessageEntity {
	length := utf16Length(questionReplyHint)
	return models.MessageEntity{Type: models.MessageEntityTypeItalic, Offset: utf16Length(text) - length, Length: length}
}

// Telegram message IDs are unique within a chat, including across its topics.
type questionMessageKey struct {
	chatID    int64
	messageID int
}

// Cache only recent confirmed questions across authorized chats.
// Reply metadata covers older messages that still carry the question marker.
type questionMessages struct {
	mu   sync.Mutex
	keys [dedupeWindow]questionMessageKey
	next int
}

func (m *questionMessages) remember(key questionMessageKey) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.keys[m.next] = key
	m.next = (m.next + 1) % len(m.keys)
}

func (m *questionMessages) contains(key questionMessageKey) bool {
	if m == nil || key.messageID <= 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.keys[:], key)
}
