package chatcommands

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"flashclaw/internal/model"
	"flashclaw/internal/turnprogress"
)

const AIStudioLabel = "查看 AI Studio 用量和月度支出上限"
const AIStudioURL = "https://aistudio.google.com/spend"

func UsageLines(usage model.AccountUsage, err error) []string {
	if errors.Is(err, model.ErrUsageUnsupported) {
		return []string{"此供应商暂不支持查询用量。"}
	}
	if errors.Is(err, model.ErrCopilotNotLoggedIn) || errors.Is(err, model.ErrCopilotLoginExpired) || errors.Is(err, model.ErrCopilotAccessDenied) {
		_, detail := turnprogress.ModelTurnErrorDetails(err)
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
