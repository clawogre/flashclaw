package telegram

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
)

const (
	modelCallbackPrefix    = "fm:"
	providerCallbackPrefix = "fp:"
	menuLifetime           = chatcommands.MenuLifetime
	modelMenuPageSize      = 20
)

type modelMenuSource = chatcommands.ModelSource

type modelMenuAction struct {
	efforts []string
	effort  string
	label   string
	kind    string
	value   string
	page    int
}

// Only the topic worker owns a menu and its callback bindings.
type topicModelMenu struct {
	key       conversation.Key
	source    modelMenuSource
	usage     providerMenuSource
	expires   time.Time
	store     conversation.TopicModelStore
	id        string
	messageID int
	actions   []modelMenuAction
	heading   string
	choices   []modelMenuAction
	catalog   bool
}

func (m *topicModelMenu) serve(ctx context.Context, b *bot.Bot, click *questionCallback, logger *zap.Logger) {
	if m.source == nil || m.store == nil {
		return
	}
	if click == nil {
		m.showProviders(ctx, b, logger)
		return
	}
	action, ok := m.action(*click)
	if !ok {
		servicelog.Debug(ctx, "topic model selection rejected", zap.String("channel", "telegram"), zap.Int64("chat_id", m.key.ChatID),
			zap.Int("thread_id", m.key.ThreadID), zap.String("reason", "invalid_or_stale_menu"))
		return
	}
	switch action.kind {
	case "providers":
		m.showProviders(ctx, b, logger)
	case "catalog":
		m.showCatalog(ctx, b, action.value, logger)
	case "page":
		m.render(ctx, b, action.page, logger)
	case "efforts":
		ref, effort, err := m.store.TopicModel(ctx, m.key)
		if err != nil {
			logger.Warn("Read Telegram topic model failed", zap.Error(err))
			m.send(ctx, b, "无法读取此话题的模型选择。", nil, logger)
			return
		}
		heading, choices := chatcommands.EffortMenu(action.value, action.efforts, ref, effort)
		m.heading, m.choices, m.catalog = heading, telegramChoices(choices), true
		m.render(ctx, b, 0, logger)
	case "fixed", "follow":
		if action.kind == "fixed" {
			if _, err := m.source.ResolveTopicModel(action.value, action.effort); err != nil {
				servicelog.Debug(ctx, "topic model selection rejected", zap.String("channel", "telegram"), zap.Int64("chat_id", m.key.ChatID),
					zap.Int("thread_id", m.key.ThreadID), zap.String("reason", "model_validation_failed"), zap.String("requested_model_ref", action.value))
				m.send(ctx, b, "所选模型不可用，请使用 /models 重选。", nil, logger)
				return
			}
		}
		if err := m.store.SetTopicModel(conversation.WithModelChoiceDefault(ctx, m.source.DefaultModelRef()), m.key, action.value, action.effort); err != nil {
			logger.Warn("Save Telegram topic model failed", zap.Error(err))
			m.send(ctx, b, "无法保存此话题的模型选择。", nil, logger)
			return
		}
		m.showProviders(ctx, b, logger)
	}
}

func (m *topicModelMenu) action(click questionCallback) (modelMenuAction, bool) {
	i, err := strconv.Atoi(click.action)
	if m.id == "" || time.Now().After(m.expires) || click.id != m.id || click.messageID != m.messageID || err != nil || i < 0 || i >= len(m.actions) {
		return modelMenuAction{}, false
	}
	return m.actions[i], true
}

func (m *topicModelMenu) showProviders(ctx context.Context, b *bot.Bot, logger *zap.Logger) {
	m.id = ""
	ref, effort, err := m.store.TopicModel(ctx, m.key)
	if err != nil {
		logger.Warn("Read Telegram topic model failed", zap.Error(err))
		m.send(ctx, b, "无法读取此话题的模型选择。", nil, logger)
		return
	}
	m.heading = chatcommands.CurrentModel(m.source, ref, effort)
	m.choices = telegramChoices(chatcommands.ProvidersFor(m.source, "catalog"))
	m.catalog = false
	m.render(ctx, b, 0, logger)
}

func (m *topicModelMenu) showCatalog(ctx context.Context, b *bot.Bot, id string, logger *zap.Logger) {
	heading, choices := chatcommands.Catalog(ctx, m.source, id)
	m.heading, m.choices, m.catalog = heading, telegramChoices(choices), true
	m.render(ctx, b, 0, logger)
}

func telegramChoices(choices []chatcommands.Action) []modelMenuAction {
	var result []modelMenuAction
	for _, choice := range choices {
		result = append(result, modelMenuAction{label: choice.Label, kind: choice.Kind, value: choice.Value, effort: choice.Effort, efforts: choice.Efforts})
	}
	return result
}

func (m *topicModelMenu) render(ctx context.Context, b *bot.Bot, page int, logger *zap.Logger) {
	first := page * modelMenuPageSize
	last := min(first+modelMenuPageSize, len(m.choices))
	var actions []modelMenuAction
	prefix := modelCallbackPrefix
	switch {
	case m.usage != nil:
		prefix = providerCallbackPrefix
	case m.catalog:
		actions = append(actions, modelMenuAction{label: "返回供应商列表", kind: "providers"})
	default:
		actions = append(actions, modelMenuAction{label: "跟随全局默认", kind: "follow"})
	}
	actions = append(actions, m.choices[first:last]...)
	if page > 0 {
		actions = append(actions, modelMenuAction{label: "上一页", kind: "page", page: page - 1})
	}
	if last < len(m.choices) {
		actions = append(actions, modelMenuAction{label: "下一页", kind: "page", page: page + 1})
	}
	id := generatedid.New(generatedid.Menu)
	rows := make([][]models.InlineKeyboardButton, 0, len(actions))
	for i, action := range actions {
		rows = append(rows, []models.InlineKeyboardButton{{
			Text:         chatcommands.LimitLabel(action.label, 64),
			CallbackData: fmt.Sprintf("%s%s:%d", prefix, id, i),
		}})
	}
	m.id = ""
	messageID := m.send(ctx, b, m.heading, models.InlineKeyboardMarkup{InlineKeyboard: rows}, logger)
	if messageID != 0 {
		m.id, m.messageID, m.actions = id, messageID, actions
		m.expires = time.Now().Add(menuLifetime)
	}
}

func (m *topicModelMenu) send(ctx context.Context, b *bot.Bot, text string, markup models.ReplyMarkup, logger *zap.Logger, entities ...models.MessageEntity) int {
	msg, err := sendTelegram(ctx, m.key.ChatID, outboxSendText, 10*time.Second, b.SendMessage, &bot.SendMessageParams{
		ChatID: m.key.ChatID, MessageThreadID: m.key.ThreadID, Text: text, ReplyMarkup: markup, Entities: entities,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
	})
	noteBotMessage(ctx, msg, err)
	if err == nil && msg != nil && msg.ID > 0 && messageKey(msg) == m.key {
		return msg.ID
	}
	logger.Warn("Telegram provider or model menu delivery failed", zap.String("outcome", telegramRequestOutcome(err, false, "sent")))
	return 0
}
