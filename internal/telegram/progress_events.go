package telegram

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func toolRoundTextLine(text string) string {
	// The marker counts toward the line budget; leave room for the timestamp
	// and nearby records in the progress message.
	const maxUnits = turnProgressMaxUTF16 / 2
	const prefix = "💬 "
	line := strings.Join(strings.Fields(text), " ")
	if line == "" {
		return ""
	}
	units, ellipsis := len(utf16.Encode([]rune(prefix))), 0
	for i, r := range line {
		if units < maxUnits {
			ellipsis = i
		}
		units += utf16.RuneLen(r)
		if units > maxUnits {
			return prefix + strings.TrimRight(line[:ellipsis], " ") + "…"
		}
	}
	return prefix + line
}

func compactionProgressLine(event conversation.CompactionProgress) string {
	switch event.Phase {
	case conversation.CompactionStarted:
		return "📂 正在压缩上下文…"
	case conversation.CompactionCompleted:
		if event.Result.AfterTokens >= event.Result.BeforeTokens {
			return "📁 上下文压缩完成"
		}
		return "📁 上下文压缩完成 " + formatEstimatedTokens(event.Result.BeforeTokens) + " → " + formatEstimatedTokens(event.Result.AfterTokens) + "（文本估算）"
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
	case "get_image":
		label = "🖼 查看"
	case "read_file":
		label = "🔍 查看"
	case "write_file":
		label = "✏️ 编辑"
	case "run_shell", "start_shell":
		return "🛠️ " + detail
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
