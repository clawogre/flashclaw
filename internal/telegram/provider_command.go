package telegram

import (
	"context"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
)

type providerMenuSource = chatcommands.UsageSource

func (m *topicModelMenu) serveUsage(ctx context.Context, b *bot.Bot, click *questionCallback, logger *zap.Logger) {
	if m.usage == nil {
		return
	}
	if click == nil {
		m.heading = "请选择要查询用量的供应商。"
		m.choices = telegramChoices(chatcommands.ProvidersFor(m.usage, "usage"))
		if len(m.choices) == 0 {
			m.id = ""
			m.send(ctx, b, "没有已配置的供应商。", nil, logger)
			return
		}
		m.render(ctx, b, 0, logger)
		return
	}
	action, ok := m.action(*click)
	if !ok {
		return
	}
	if action.kind == "page" {
		m.render(ctx, b, action.page, logger)
		return
	}
	m.id = ""
	if studio, ok := m.usage.(interface{ ProviderUsesAIStudio(string) bool }); ok && studio.ProviderUsesAIStudio(action.value) {
		const label = chatcommands.AIStudioLabel
		m.send(ctx, b, label, nil, logger, models.MessageEntity{
			Type: models.MessageEntityTypeTextLink, Length: len(utf16.Encode([]rune(label))),
			URL: chatcommands.AIStudioURL,
		})
		return
	}
	load, cancel := context.WithTimeout(ctx, 15*time.Second)
	usage, err := m.usage.ProviderUsage(load, action.value)
	cancel()
	heading := "供应商 " + chatcommands.LimitLabel(chatcommands.ProviderLabel(m.usage, action.value), 100)
	page := heading
	for _, line := range chatcommands.UsageLines(usage, err) {
		if len(utf16.Encode([]rune(page+"\n"+line))) > 4000 {
			if m.send(ctx, b, page, nil, logger) == 0 {
				return
			}
			page = heading
		}
		page += "\n" + line
	}
	m.send(ctx, b, page, nil, logger)
}
