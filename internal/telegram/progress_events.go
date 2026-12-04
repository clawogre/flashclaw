package telegram

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func toolRoundTextLine(text string) string {
	const maxUnits = turnProgressMaxUTF16 / 2
	line := strings.Join(strings.Fields(text), " ")
	if line == "" {
		return ""
	}
	return limitProgressLine("💬 ", line, maxUnits)
}

func silentCompletionLine(reason string) string {
	line := strings.ReplaceAll(summaryLineBreaks.Replace(reason), "\n", " ")
	return limitProgressLine("💤 ", line, turnProgressMaxUTF16-len("15:04 "))
}

func limitProgressLine(prefix, line string, maxUnits int) string {
	units, ellipsis := utf16Units(prefix), 0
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
		return "📂 正在压缩上下文 " + formatEstimatedTokens(event.Result.BeforeTokens) + " …"
	case conversation.CompactionCompleted:
		return "📁 上下文压缩完成 " + formatEstimatedTokens(event.Result.AfterTokens)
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

// Tool activity details are already bounded display labels, not tool payloads.
func toolActivityLine(name, detail string) string {
	var label string
	switch name {
	case "import_image":
		label = "📥 导入"
	case "get_image":
		label = "🖼 查看"
	case "read_file":
		label = "🔍 查看"
	case "write_file":
		label = "✏️ 编辑"
	case "exec_shell":
		return "🛠️ " + detail
	case "shell_handoff":
		return "🚀 启动任务：「" + detail + "」"
	case "query_shell":
		return "🔎 查询任务：「" + detail + "」"
	case "wait_for":
		return "⏳ 等待 " + detail + " 秒"
	case "manage_ticker":
		action, timer, _ := strings.Cut(detail, " ")
		switch action {
		case "list":
			return "🗓️ 查询定时器"
		case "set":
			return "▶️ 启动定时器 " + timer
		case "remove":
			return tickerStopLine(timer)
		}
		return ""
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

func tickerStopLine(name string) string {
	return "⏹️ 终止定时器 " + name
}
