package chatcommands

import (
	"context"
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

func ProviderUsageLines(ctx context.Context, source UsageSource, id string) []string {
	usage, err := source.ProviderUsage(ctx, id)
	if errors.Is(err, model.ErrUsageUnsupported) && arkWithoutIAM(source, id) {
		return []string{"未配置 IAM AK/SK，无法查询订阅和用量。"}
	}
	return UsageLines(usage, err)
}

func UsageLines(usage model.AccountUsage, err error) []string {
	if errors.Is(err, model.ErrUsageUnsupported) {
		return []string{"此供应商暂不支持查询用量。"}
	}
	if errors.Is(err, model.ErrCopilotNotLoggedIn) || errors.Is(err, model.ErrCopilotLoginExpired) || errors.Is(err, model.ErrCopilotAccessDenied) {
		_, detail := turnprogress.ModelTurnErrorDetails(err)
		return []string{detail}
	}
	if usage.AProxy != nil && err == nil {
		return aProxyUsageLines(*usage.AProxy)
	}
	if usage.XProxy != nil && err == nil {
		return xProxyUsageLines(*usage.XProxy)
	}
	var lines []string
	if usage.Plan != "" {
		lines = append(lines, "套餐档位："+usage.Plan)
	}
	if usage.Status != "" {
		lines = append(lines, "订阅状态："+usage.Status)
	}
	if !usage.Expires.IsZero() {
		lines = append(lines, "订阅到期："+usageTime(usage.Expires))
	}
	if err != nil {
		if len(lines) == 0 && len(usage.Groups) == 0 {
			return []string{"查询失败。"}
		}
		lines = append([]string{"仅取得部分数据。"}, lines...)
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

func aProxyUsageLines(usage model.AProxyUsage) []string {
	lines := snapshotHeading(nil, "当月用量", usage.QuotaStatus)
	if q := usage.Monthly; q != nil {
		used := fmt.Sprintf("已用 %.2f %s", q.Used, q.Unit)
		if q.Total > 0 {
			used += fmt.Sprintf("（%.1f%%）", 100*q.Used/q.Total)
		}
		lines = append(lines, fmt.Sprintf("订阅窗口：总额 %.2f %s，%s，剩余 %.2f %s，下次重置 %s",
			q.Total, q.Unit, used, q.Remaining, q.Unit, localSnapshotTime(q.Reset)))
	} else if !usage.QuotaStatus.Invalid && !usage.QuotaStatus.FileModified.IsZero() {
		lines = append(lines, "订阅窗口无数据。")
	}
	lines = snapshotHeading(lines, "模型负载", usage.ModelsStatus)
	if len(usage.Models) == 0 && !usage.ModelsStatus.Invalid && !usage.ModelsStatus.FileModified.IsZero() {
		lines = append(lines, "模型列表无数据。")
	}
	for _, entry := range usage.Models {
		load := "无负载数据"
		switch entry.Load {
		case "high":
			load = "高"
		case "medium":
			load = "中"
		case "low":
			load = "低"
		}
		if entry.Factor != "" {
			load += "（" + entry.Factor + "）"
		}
		lines = append(lines, entry.Name+"："+load)
	}
	return lines
}

func snapshotHeading(lines []string, title string, status model.SnapshotStatus) []string {
	if !status.FileModified.IsZero() {
		title += "（文件更新于 " + localSnapshotTime(status.FileModified) + "）"
	}
	lines = append(lines, title)
	switch {
	case status.Invalid:
		return append(lines, "今日快照无法读取或没有有效记录。")
	case status.FileModified.IsZero():
		return append(lines, "今日快照尚无数据。")
	case status.Fallback:
		return append(lines, "最新记录不完整或不可用，已使用上一条有效记录。")
	default:
		return lines
	}
}

func localSnapshotTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }

func xProxyUsageLines(usage model.XProxyUsage) []string {
	lines := []string{"账号额度"}
	switch {
	case !usage.HasQuota:
		lines = append(lines, "账号额度暂不可用。")
	case len(usage.Pools) == 0:
		lines = append(lines, "暂无额度池。")
	}
	for _, pool := range usage.Pools {
		line := pool.Name + "：不限额"
		if !pool.Unlimited {
			line = fmt.Sprintf("%s：总额 %g，已用 %g，剩余 %g", pool.Name, pool.Limit, pool.Used, pool.Remaining)
		}
		if !usage.Reset.IsZero() {
			line += "，下次重置 " + usageTime(usage.Reset)
		}
		lines = append(lines, line)
	}
	for _, name := range usage.LiveLimited {
		lines = append(lines, name+"：代理已观测到额度拒绝；账号额度缓存可能尚未更新。")
	}
	lines = append(lines, "本次代理进程用量（代理重启后重新统计）")
	if len(usage.Observed) == 0 {
		return append(lines, "暂无记录。")
	}
	for _, entry := range usage.Observed {
		lines = append(lines, fmt.Sprintf("%s：成功 %d，错误 %d，输入 Token %d，输出 Token %d",
			entry.Model, entry.Requests, entry.Errors, entry.InputTokens, entry.OutputTokens))
	}
	return lines
}
