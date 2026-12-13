package telegram

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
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
	spec      tools.TelegramQuestion
	history   string
	multi     bool
	selected  uint8
}

func newPendingQuestion(k conversation.Key, spec tools.TelegramQuestion) *pendingQuestion {
	return &pendingQuestion{
		key: k, id: generatedid.New(generatedid.Question), spec: spec, history: spec.HistoryText(),
		multi: spec.Mode == tools.QuestionMulti,
	}
}

func (q *pendingQuestion) submitAction() string {
	// Bind submit to the selections displayed on that keyboard. An old
	// keyboard (including after an uncertain edit) cannot submit other choices.
	return "s" + strconv.Itoa(int(q.selected))
}

func (q *pendingQuestion) keyboard() models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0, len(q.spec.Options)+1)
	prefix := questionCallbackPrefix + q.id + ":"
	for i, option := range q.spec.Options {
		label := option.Label()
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

func (q *pendingQuestion) logReceipt(ctx context.Context, operation, outcome string, receipt *models.Message, details ...zap.Field) {
	fields := []zap.Field{zap.String("question_id", q.id), zap.Int64("chat_id", q.key.ChatID), zap.Int("thread_id", q.key.ThreadID),
		zap.Int("expected_message_id", q.messageID), zap.String("operation", operation), zap.String("outcome", outcome)}
	if receipt != nil {
		fields = append(fields, zap.Int("message_id", receipt.ID), zap.Int64("receipt_chat_id", receipt.Chat.ID), zap.Int("receipt_thread_id", receipt.MessageThreadID))
	}
	servicelog.Debug(ctx, "Telegram question card", append(fields, details...)...)
}

func observeQuestionRequest[P any](ctx context.Context, q *pendingQuestion, operation string, kind outboxOperationKind, timeout time.Duration,
	send func(context.Context, *P) (*models.Message, error), params *P) (*models.Message, int, error) {
	q.logReceipt(ctx, operation, "submitted", nil)
	request, observation := observeTelegramRequest(ctx, func(attempt int) {
		q.logReceipt(ctx, operation, "attempted", nil, zap.Int("attempt", attempt))
	})
	m, err := sendTelegram(request, q.key.ChatID, kind, timeout, send, params)
	return m, observation.count(), err
}

func (q *pendingQuestion) logRequestResult(ctx context.Context, operation, outcome string, receipt *models.Message, attempts int) {
	fields := []zap.Field{zap.Int("attempt_count", attempts)}
	if attempts == 0 {
		fields = append(fields, zap.String("reason", outcome))
		outcome = "not_attempted"
	}
	q.logReceipt(ctx, operation, outcome, receipt, fields...)
}

func (q *pendingQuestion) send(ctx context.Context, b *bot.Bot) error {
	m, attempts, err := observeQuestionRequest(ctx, q, "send", outboxSendText, sendTimeout, b.SendMessage, &bot.SendMessageParams{
		ChatID:             q.key.ChatID,
		MessageThreadID:    q.key.ThreadID,
		Text:               q.spec.Text,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
		ReplyMarkup:        q.keyboard(),
	})
	noteBotMessage(ctx, m, err)
	valid := m != nil && m.ID > 0 && messageKey(m) == q.key
	q.logRequestResult(ctx, "send", telegramRequestOutcome(err, valid, "acknowledged"), m, attempts)
	if err != nil {
		return err
	}
	if !valid {
		return errors.New("question message not confirmed by Telegram")
	}
	q.messageID = m.ID
	return nil
}

func (q *pendingQuestion) editKeyboard(ctx context.Context, b *bot.Bot, markup models.InlineKeyboardMarkup, logger *zap.Logger) bool {
	m, attempts, err := observeQuestionRequest(ctx, q, "edit_keyboard", outboxEditKeyboard, questionEditTimeout, b.EditMessageReplyMarkup, &bot.EditMessageReplyMarkupParams{
		ChatID: q.key.ChatID, MessageID: q.messageID, ReplyMarkup: markup,
	})
	confirmed := err == nil && m != nil && m.ID == q.messageID && messageKey(m) == q.key
	q.logRequestResult(ctx, "edit_keyboard", telegramRequestOutcome(err, confirmed, "acknowledged"), m, attempts)
	if !confirmed && ctx.Err() == nil {
		logger.Warn("Telegram question keyboard edit failed", zap.String("outcome", telegramRequestOutcome(err, false, "edited")))
	}
	return confirmed
}

func (q *pendingQuestion) close(ctx context.Context, b *bot.Bot, selected uint8, logger *zap.Logger) {
	if q == nil {
		return
	}
	params := &bot.EditMessageTextParams{
		ChatID: q.key.ChatID, MessageID: q.messageID,
		RichMessage: q.richResult(selected),
		ReplyMarkup: models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}},
	}
	operation := "close_rich"
	m, attempts, err := observeQuestionRequest(ctx, q, operation, outboxEditText, questionEditTimeout, b.EditMessageText, params)
	if ctx.Err() == nil && richQuestionEditUnsupported(err) {
		q.logReceipt(ctx, operation, "fallback", m, zap.Int("attempt_count", attempts))
		operation = "close_plain"
		params.RichMessage = nil
		params.Text = q.spec.ClosedText(selected)
		params.Entities = q.resultEntities(selected)
		params.LinkPreviewOptions = &models.LinkPreviewOptions{IsDisabled: new(true)}
		m, attempts, err = observeQuestionRequest(ctx, q, operation, outboxEditText, questionEditTimeout, b.EditMessageText, params)
	}
	confirmed := err == nil && m != nil && m.ID == q.messageID && messageKey(m) == q.key
	q.logRequestResult(ctx, operation, telegramRequestOutcome(err, confirmed, "acknowledged"), m, attempts)
	if ctx.Err() == nil && !confirmed {
		logger.Warn("Telegram question result edit failed", zap.String("outcome", telegramRequestOutcome(err, false, "edited")))
	}
}

func (q *pendingQuestion) richResult(selected uint8) *models.InputRichMessage {
	rows := make([]models.RichText, 0, 3*len(q.spec.Options))
	for i, option := range q.spec.Options {
		if i > 0 {
			rows = append(rows, models.RichText{PlainText: "\n"})
		}
		label := models.RichText{PlainText: option.Label()}
		if selected&(1<<i) == 0 {
			label = models.RichText{
				Type:                  models.RichTextTypeStrikethrough,
				RichTextStrikethrough: &models.RichTextStrikethrough{Text: label},
			}
		}
		rows = append(rows,
			models.RichText{PlainText: tools.ClosedOptionPrefix(i, selected)},
			models.RichText{Type: models.RichTextTypeItalic, RichTextItalic: &models.RichTextItalic{Text: label}},
		)
	}
	return &models.InputRichMessage{
		SkipEntityDetection: true,
		Blocks: []models.InputRichBlock{
			{Type: models.RichBlockTypeParagraph, InputRichBlockParagraph: &models.InputRichBlockParagraph{
				Text: models.RichText{PlainText: q.spec.Text},
			}},
			{Type: models.RichBlockTypeDivider, InputRichBlockDivider: &models.InputRichBlockDivider{}},
			{Type: models.RichBlockTypeParagraph, InputRichBlockParagraph: &models.InputRichBlockParagraph{
				Text: models.RichText{Array: rows},
			}},
		},
	}
}

// closedQuestionRichText recognizes the structured result sent by richResult.
func closedQuestionRichText(message *models.RichMessage) string {
	if message == nil || len(message.Blocks) != 3 {
		return ""
	}
	blocks := message.Blocks
	prompt, options := blocks[0].RichBlockParagraph, blocks[2].RichBlockParagraph
	if blocks[0].Type != models.RichBlockTypeParagraph || prompt == nil ||
		blocks[1].Type != models.RichBlockTypeDivider || blocks[1].RichBlockDivider == nil ||
		blocks[2].Type != models.RichBlockTypeParagraph || options == nil ||
		!isLiteralRichText(prompt.Text) || prompt.Text.PlainText == "" {
		return ""
	}

	var text strings.Builder
	text.WriteString(prompt.Text.PlainText)
	rows := options.Text.Array
	count := 0
	for len(rows) != 0 {
		newline := ""
		if count > 0 {
			// Adjacent literal text may be returned as a single string.
			if isLiteralRichText(rows[0]) && rows[0].PlainText == "\n" {
				rows = rows[1:]
			} else {
				newline = "\n"
			}
		}
		if count == 8 || len(rows) < 2 || !isLiteralRichText(rows[0]) ||
			rows[1].Type != models.RichTextTypeItalic || rows[1].RichTextItalic == nil {
			return ""
		}
		prefix, label := rows[0].PlainText, rows[1].RichTextItalic.Text
		switch prefix {
		case newline + tools.ClosedOptionPrefix(count, 0):
			if label.Type != models.RichTextTypeStrikethrough || label.RichTextStrikethrough == nil {
				return ""
			}
			label = label.RichTextStrikethrough.Text
		case newline + tools.ClosedOptionPrefix(count, 1<<count):
		default:
			return ""
		}
		if !isLiteralRichText(label) || label.PlainText == "" || strings.ContainsAny(label.PlainText, "\r\n\u2028\u2029") {
			return ""
		}
		text.WriteByte('\n')
		text.WriteString(strings.TrimPrefix(prefix, newline))
		text.WriteString(label.PlainText)
		rows = rows[2:]
		count++
	}
	if count < 2 {
		return ""
	}
	return text.String()
}

func isLiteralRichText(text models.RichText) bool {
	return text.Type == "" && text.Array == nil
}

func (q *pendingQuestion) resultEntities(selected uint8) []models.MessageEntity {
	offset := utf16Length(q.spec.Text)
	entities := make([]models.MessageEntity, 0, 2*len(q.spec.Options))
	for i, option := range q.spec.Options {
		offset += 1 + utf16Length(tools.ClosedOptionPrefix(i, selected))
		length := utf16Length(option.Label())
		entity := models.MessageEntity{Type: models.MessageEntityTypeItalic, Offset: offset, Length: length}
		entities = append(entities, entity)
		if selected&(1<<i) == 0 {
			entity.Type = models.MessageEntityTypeStrikethrough
			entities = append(entities, entity)
		}
		offset += length
	}
	return entities
}

func richQuestionEditUnsupported(err error) bool {
	// Match only explicit compatibility rejections from the Bot API. The SDK
	// wraps API 400 responses directly with ErrorBadRequest.
	if errors.Unwrap(err) != bot.ErrorBadRequest {
		return false
	}
	description := strings.ToLower(strings.TrimPrefix(err.Error(), bot.ErrorBadRequest.Error()+", "))
	description = strings.TrimSpace(strings.TrimPrefix(description, "bad request:"))
	switch strings.TrimSuffix(description, ".") {
	case "message text is empty", "rich_message is not supported", "unknown parameter rich_message",
		"rich message editing is not supported", "cannot convert a non-rich message to a rich message":
		return true
	}
	return false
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
	return routeMenuCallback(q, chatID, userID, questionCallbackPrefix)
}

func routeMenuCallback(q *models.CallbackQuery, chatID, userID int64, prefix string) (conversation.Key, questionCallback, bool) {
	m := q.Message.Message
	if q.From.ID != userID || q.From.IsBot || q.InlineMessageID != "" || q.GameShortName != "" ||
		q.Message.Type != models.MaybeInaccessibleMessageTypeMessage || m == nil || m.Date == 0 || m.Chat.ID != chatID || m.ID <= 0 {
		return conversation.Key{}, questionCallback{}, false
	}
	data, ok := strings.CutPrefix(q.Data, prefix)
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
	choice := tools.QuestionChoice(c.action, len(q.spec.Options))
	if choice == 0 {
		return 0
	}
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
	return tools.QuestionSelection("Telegram", mask, count)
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
