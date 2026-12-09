package turnprogress

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

const (
	MaxUTF16        = 4096
	MaxSummaryLines = 24
	FinishTimeout   = 4 * time.Second
	summaryMaxRunes = 100
	timestampLayout = "15:04:05 "
)

// Observe connects the shared public events to the current turn's progress.
func Observe(ctx context.Context, summary, roundText func(string), activity func(string, string), compaction func(conversation.CompactionProgress)) context.Context {
	ctx = conversation.WithReasoningSummarySink(ctx, summary)
	ctx = conversation.WithToolRoundTextSink(ctx, roundText)
	ctx = tools.WithActivitySink(ctx, activity)
	return conversation.WithCompactionObserver(ctx, compaction)
}

var BeijingLocation = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	// Keep Beijing time independent of the server's local zone even if the
	// deployed environment has no IANA time zone data.
	return time.FixedZone("Asia/Shanghai", 8*60*60)
}()

func Timestamp(at time.Time, text string) string {
	return at.In(BeijingLocation).Format(timestampLayout) + text
}

func SingleLine(text string) string {
	return strings.ReplaceAll(summaryLineBreaks.Replace(text), "\n", " ")
}

// Use the plain form to skip decoration-only lines and for plain-text progress.
var (
	summaryLineBreaks  = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")
	summaryLinks       = regexp.MustCompile(`!?\[([^]\[]+)\]\([^)]*\)`)
	summaryEmphasis    = regexp.MustCompile(`\*([^*]+)\*`)
	summaryDecorations = strings.NewReplacer("**", "", "__", "", "~~", "", "\x60", "")
)

func SummaryEntry(text string) string {
	if line := SummaryLine(text); line != "" {
		return "🧠 " + line
	}
	return ""
}

// SummaryMarkdownEntry keeps inline markup in the first visible summary line.
func SummaryMarkdownEntry(text string) string {
	if line := summaryLine(text, true); line != "" {
		return "🧠 " + line
	}
	return ""
}

func SummaryLine(text string) string {
	return summaryLine(text, false)
}

func summaryLine(text string, markdown bool) string {
	text = summaryLineBreaks.Replace(strings.TrimSpace(text))
	for text != "" {
		raw, rest, _ := strings.Cut(text, "\n")
		text = rest
		line := strings.TrimSpace(raw)
		if mark, rest, ok := strings.Cut(line, " "); ok && (mark == ">" || mark == "-" || mark == "*" || (mark != "" && strings.Trim(mark, "#") == "")) {
			line = rest
		}
		plain := summaryLinks.ReplaceAllString(line, "$1")
		plain = summaryDecorations.Replace(plain)
		plain = strings.TrimSpace(summaryEmphasis.ReplaceAllString(plain, "$1"))
		if plain == "" {
			continue
		}
		if !markdown {
			line = plain
		}
		line = strings.TrimSpace(line)
		count := 0
		for i := range line {
			if count == summaryMaxRunes {
				return strings.TrimSpace(line[:i]) + "…"
			}
			count++
		}
		return strings.Clone(line)
	}
	return ""
}

func ToolRoundTextLine(text string) string {
	const maxUnits = MaxUTF16 / 2
	line := strings.Join(strings.Fields(text), " ")
	if line == "" {
		return ""
	}
	return LimitLine("💬 ", line, maxUnits)
}

// SilentCompletionLine formats the terminal reason within the timestamped progress budget.
func SilentCompletionLine(reason string) string {
	return LimitLine("💤 ", SingleLine(reason), MaxUTF16-len(timestampLayout))
}

func LimitLine(prefix, line string, maxUnits int) string {
	units, ellipsis := UTF16Units(prefix), 0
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

// Tool activity details are already bounded display labels, not tool payloads.
func ToolActivityLine(name, detail string) string {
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
		seconds, err := strconv.Atoi(detail)
		if err != nil || seconds <= 0 {
			return ""
		}
		minutes, remainder := seconds/60, seconds%60
		switch {
		case minutes == 0:
			return fmt.Sprintf("⏳ 等待 %d秒", remainder)
		case remainder == 0:
			return fmt.Sprintf("⏳ 等待 %d分", minutes)
		default:
			return fmt.Sprintf("⏳ 等待 %d分%d秒", minutes, remainder)
		}
	case "manage_ticker":
		action, timer, _ := strings.Cut(detail, " ")
		switch action {
		case "list":
			return "🗓️ 查询定时器"
		case "set":
			return "▶️ 启动定时器 " + timer
		case "remove":
			return TickerStopLine(timer)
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

func TickerTriggerLine(event conversation.TickerEvent, resume bool) string {
	status := " 触发"
	if resume {
		status = " 正在处理"
	}
	return "⏱️ 定时器 " + event.Name + status
}

// TickerEntry groups the trigger and its terminal line as one display entry.
func TickerEntry(at time.Time, event conversation.TickerEvent, resume, showStop bool) string {
	text := Timestamp(at, TickerTriggerLine(event, resume))
	if event.Last && showStop {
		text += "\n" + Timestamp(at, TickerStopLine(event.Name))
	}
	return text
}

func TickerStopLine(name string) string {
	return "⏹️ 终止定时器 " + name
}

// AppendVisible keeps complete recent lines within the shared display budget.
func AppendVisible(lines []string, units int, line string) ([]string, int) {
	units += UTF16Units(line)
	if len(lines) != 0 {
		units++
	}
	lines = append(lines, line)
	for units > MaxUTF16 && len(lines) > 1 {
		units -= UTF16Units(lines[0]) + 1
		lines[0] = ""
		lines = lines[1:]
	}
	return lines, units
}

func UTF16Units(text string) int {
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
	}
	return units
}
