package telegram

import (
	"strconv"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func compactionProgressLine(event conversation.CompactionProgress) string {
	switch event.Phase {
	case conversation.CompactionStarted:
		return "📂 正在压缩上下文…"
	case conversation.CompactionCompleted:
		return "📁 上下文压缩完成 " + formatEstimatedTokens(event.Result.BeforeTokens) + " → " + formatEstimatedTokens(event.Result.AfterTokens)
	default:
		return ""
	}
}

func formatEstimatedTokens(tokens int64) string {
	precision := 1
	if tokens < 1_000 {
		precision = 3
	}
	inThousands := strconv.FormatFloat(float64(tokens)/1_000, 'f', precision, 64)
	return strings.TrimRight(strings.TrimRight(inThousands, "0"), ".") + "k"
}

// Registry activity details are already bounded display labels, not tool payloads.
func toolActivityLine(name, detail string) string {
	var label string
	switch name {
	case "read_file":
		label = "🔍 查看"
	case "write_file":
		label = "✏️ 编辑"
	case "run_shell":
		return "🛠️ " + detail
	case "send_telegram_media":
		return "📎 发送 Telegram 附件"
	case "list_skills":
		return "📚 查询技能列表"
	case "load_skill":
		label = "📖 加载技能"
	default:
		return ""
	}
	if detail != "" {
		label += " " + detail
	}
	return label
}
