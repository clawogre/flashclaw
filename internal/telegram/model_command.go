package telegram

import (
	"context"
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

const (
	modelCallbackPrefix    = "fm:"
	providerCallbackPrefix = "fp:"
	menuLifetime           = 5 * time.Minute
	modelMenuPageSize      = 20
)

type modelMenuSource interface {
	conversation.TopicModelResolver
	DefaultModelRef() string
	ModelProviders() []string
	ModelCatalog(context.Context, string) ([]model.CatalogEntry, bool, error)
}

type modelMenuAction struct {
	label string
	kind  string
	value string
	page  int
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
		return
	}
	switch action.kind {
	case "providers":
		m.showProviders(ctx, b, logger)
	case "catalog":
		m.showCatalog(ctx, b, action.value, logger)
	case "page":
		m.render(ctx, b, action.page, logger)
	case "fixed", "follow":
		if action.kind == "fixed" {
			if source, ok := m.source.(interface {
				ValidateTopicModelChoice(context.Context, string) error
			}); ok {
				load, cancel := context.WithTimeout(ctx, 15*time.Second)
				err := source.ValidateTopicModelChoice(load, action.value)
				cancel()
				if err != nil {
					_, detail := turnErrorDetails(err)
					m.send(ctx, b, detail, nil, logger)
					return
				}
			}
			if _, err := m.source.ResolveTopicModel(action.value); err != nil {
				m.send(ctx, b, "所选模型不可用，请使用 /models 重选。", nil, logger)
				return
			}
		}
		if err := m.store.SetTopicModel(ctx, m.key, action.value); err != nil {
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
	ref, err := m.store.TopicModel(ctx, m.key)
	if err != nil {
		logger.Warn("Read Telegram topic model failed", zap.Error(err))
		m.send(ctx, b, "无法读取此话题的模型选择。", nil, logger)
		return
	}
	mode := "固定选择"
	unavailable := ""
	if ref == "" {
		ref, mode = m.source.DefaultModelRef(), "跟随全局默认"
	} else if _, err := m.source.ResolveTopicModel(ref); err != nil {
		unavailable = "\n所选模型不可用，请使用 /models 重选。"
	}
	m.heading = "当前模型（" + mode + "）\n" + limitModelLabel(ref, 400) + unavailable
	m.choices = nil
	m.catalog = false
	for _, id := range m.source.ModelProviders() {
		m.choices = append(m.choices, modelMenuAction{label: providerDisplayName(m.source, id), kind: "catalog", value: id})
	}
	m.render(ctx, b, 0, logger)
}

func (m *topicModelMenu) showCatalog(ctx context.Context, b *bot.Bot, id string, logger *zap.Logger) {
	load, cancel := context.WithTimeout(ctx, 15*time.Second)
	entries, cached, err := m.source.ModelCatalog(load, id)
	cancel()
	name := providerDisplayName(m.source, id)
	m.heading = "供应商 " + limitModelLabel(name, 400)
	live, _ := m.source.(interface{ LiveModelCatalog(string) bool })
	if name != id && (live == nil || !live.LiveModelCatalog(id)) {
		m.heading += "\n目录未验证当前账号或档位能否调用这些模型。"
	}
	if err != nil {
		if live != nil && live.LiveModelCatalog(id) {
			_, detail := turnErrorDetails(err)
			m.heading += "\n" + detail
		} else {
			m.heading += "\n自动发现失败。"
		}
		if cached {
			m.heading += "已合并上次发现的目录。"
		}
	}
	if len(entries) == 0 {
		m.heading += "\n此供应商没有可选的对话模型。"
		if err == nil {
			m.heading += "目录为空，或目录中的模型不支持对话。"
		}
	}
	m.choices = nil
	m.catalog = true
	for _, entry := range entries {
		label := limitModelLabel(entry.ID, 48)
		if entry.Chat == model.ChatUnknown {
			label += " · 对话能力未知"
		}
		if entry.Stale {
			label += " · 非最新"
		}
		m.choices = append(m.choices, modelMenuAction{label: label, kind: "fixed", value: id + "/" + entry.ID})
	}
	m.render(ctx, b, 0, logger)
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
	id := rand.Text()
	rows := make([][]models.InlineKeyboardButton, 0, len(actions))
	for i, action := range actions {
		rows = append(rows, []models.InlineKeyboardButton{{
			Text:         limitModelLabel(action.label, 64),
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

func (m *topicModelMenu) send(ctx context.Context, b *bot.Bot, text string, markup models.ReplyMarkup, logger *zap.Logger) int {
	send, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := paceTelegramMessage(send, false); err != nil {
		return 0
	}
	msg, err := b.SendMessage(send, &bot.SendMessageParams{
		ChatID: m.key.ChatID, MessageThreadID: m.key.ThreadID, Text: text, ReplyMarkup: markup,
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: new(true)},
	})
	noteBotMessage(ctx, msg, err)
	noteTelegramThrottle(ctx, err)
	if err == nil && msg != nil && msg.ID > 0 && messageKey(msg) == m.key {
		return msg.ID
	}
	logger.Warn("Telegram provider or model menu delivery failed", zap.String("outcome", telegramRequestOutcome(err, false, "sent")))
	return 0
}

func providerDisplayName(source any, id string) string {
	if named, ok := source.(interface{ ProviderLabel(string) string }); ok {
		return named.ProviderLabel(id)
	}
	return id
}

func limitModelLabel(text string, maxRunes int) string {
	text = strings.Map(func(r rune) rune {
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, text)
	for i := range text {
		if maxRunes == 0 {
			return text[:i] + "…"
		}
		maxRunes--
	}
	return text
}
