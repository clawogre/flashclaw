package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/model"
)

type providerMenuSource interface {
	ModelProviders() []string
	ProviderUsage(context.Context, string) (model.AccountUsage, error)
}

func (m *topicModelMenu) serveUsage(ctx context.Context, b *bot.Bot, click *questionCallback, logger *zap.Logger) {
	if m.usage == nil {
		return
	}
	if click == nil {
		m.heading = "请选择要查询用量的供应商。"
		m.choices = nil
		for _, id := range m.usage.ModelProviders() {
			m.choices = append(m.choices, modelMenuAction{label: providerDisplayName(m.usage, id), kind: "usage", value: id})
		}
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
		const label = "查看 AI Studio 用量和月度支出上限"
		m.send(ctx, b, label, nil, logger, models.MessageEntity{
			Type: models.MessageEntityTypeTextLink, Length: len(utf16.Encode([]rune(label))),
			URL: "https://aistudio.google.com/spend",
		})
		return
	}
	load, cancel := context.WithTimeout(ctx, 15*time.Second)
	usage, err := m.usage.ProviderUsage(load, action.value)
	cancel()
	heading := "供应商 " + limitModelLabel(providerDisplayName(m.usage, action.value), 100)
	page := heading
	for _, line := range usageLines(usage, err) {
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

func usageLines(usage model.AccountUsage, err error) []string {
	if errors.Is(err, model.ErrUsageUnsupported) {
		return []string{"此供应商暂不支持查询用量。"}
	}
	if errors.Is(err, model.ErrCopilotNotLoggedIn) || errors.Is(err, model.ErrCopilotLoginExpired) || errors.Is(err, model.ErrCopilotAccessDenied) {
		_, detail := turnErrorDetails(err)
		return []string{detail}
	}
	var lines []string
	if err != nil {
		if usage.Plan == "" && usage.Status == "" && usage.Expires.IsZero() && len(usage.Groups) == 0 {
			return []string{"查询失败。"}
		}
		lines = append(lines, "仅取得部分数据。")
	}
	if usage.Plan != "" {
		lines = append(lines, "套餐档位："+usage.Plan)
	}
	if usage.Status != "" {
		lines = append(lines, "订阅状态："+usage.Status)
	}
	if !usage.Expires.IsZero() {
		lines = append(lines, "订阅到期："+usageTime(usage.Expires))
	}
	if len(usage.Groups) == 0 {
		return append(lines, "额度窗口无数据。")
	}
	for _, group := range usage.Groups {
		label := group.Name
		if group.Feature != "" {
			label += " · " + group.Feature
		}
		lines = append(lines, label)
		if len(group.Windows) == 0 {
			lines = append(lines, "额度窗口无数据。")
		}
		for _, window := range group.Windows {
			lines = append(lines, usageWindowLine(window))
		}
	}
	return lines
}

func usageWindowLine(window model.UsageWindow) string {
	name := window.Name
	if window.Duration > 0 {
		name += "（" + window.Duration.String() + "）"
	}
	var parts []string
	if window.RemainingPercent != nil {
		left := strconv.FormatFloat(*window.RemainingPercent, 'f', -1, 64)
		parts = append(parts, "剩余 "+left+"%")
	} else if window.UsedPercent != nil {
		used := strconv.FormatFloat(*window.UsedPercent, 'f', -1, 64)
		left := strconv.FormatFloat(max(0, 100-*window.UsedPercent), 'f', 6, 64)
		left = strings.TrimRight(strings.TrimRight(left, "0"), ".")
		parts = append(parts, "已用 "+used+"%", "剩余 "+left+"%")
	}
	for _, field := range []struct{ label, value string }{
		{"总额", window.Quota}, {"已用", window.Used}, {"剩余", window.Left},
	} {
		if field.value != "" {
			parts = append(parts, fmt.Sprintf("%s %s AFP", field.label, field.value))
		}
	}
	if !window.Reset.IsZero() {
		parts = append(parts, "下次重置 "+usageTime(window.Reset))
	}
	if len(parts) == 0 {
		parts = append(parts, "无数据")
	}
	return name + "：" + strings.Join(parts, "，")
}

func usageTime(value time.Time) string {
	return value.UTC().Format("2006-01-02 15:04:05.999999999 UTC")
}
