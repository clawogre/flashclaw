package turnprogress

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

const (
	MaxUTF16        = 4096
	MaxSummaryLines = 24
	FinishTimeout   = 4 * time.Second
	timestampLayout = "15:04:05 "
	// TimestampWidth is the UTF-16 width every timestamped progress line reserves
	// for its leading "HH:MM:SS " marker. Channels that reserve extra framing
	// (for example a card header) subtract it when computing their body budget.
	TimestampWidth = len(timestampLayout)
)

// Observe connects the shared public events to the current turn's progress.
func Observe(ctx context.Context, summary, roundText func(string), activity, invalidTool func(string, string), compaction func(conversation.CompactionProgress)) context.Context {
	ctx = conversation.WithReasoningSummarySink(ctx, summary)
	ctx = conversation.WithToolRoundTextSink(ctx, roundText)
	ctx = tools.WithActivitySink(ctx, activity)
	ctx = tools.WithInvalidToolCallSink(ctx, invalidTool)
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
	return strings.ReplaceAll(conversation.NormalizeReasoningLines(text), "\n", " ")
}

const summaryPrefix = "💭 "

// SummaryEntry returns the chat preview without changing the provider text.
func SummaryEntry(text string) string {
	for line := range strings.SplitSeq(conversation.NormalizeReasoningLines(text), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		count := 0
		for i := range line {
			if count == conversation.ReasoningPreviewRunes {
				return summaryPrefix + closePreviewInline(line[:i]) + "…"
			}
			count++
		}
		return summaryPrefix + line
	}
	return ""
}

func SummaryEntries(text string) []string {
	return SummaryEntriesWithin(text, MaxUTF16)
}

// SummaryEntriesWithin displays one preview if it fits with its timestamp in
// the supplied page budget. Feishu deducts its follow-up header first.
func SummaryEntriesWithin(text string, budget int) []string {
	entry := SummaryEntry(text)
	if entry == "" || TimestampWidth+UTF16Units(entry) > budget {
		return nil
	}
	return []string{entry}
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

// ShellCompletionLine describes a process exit, not a completed query or wait.
func ShellCompletionLine(event conversation.ShellCompletion) string {
	if event.State != conversation.ShellExited {
		return ""
	}
	return "🏁 任务结束：「" + conversation.ShellJobProgressName(event.Name) + "」"
}

// InvalidToolCallLine formats a model-supplied name and diagnostic argument
// preview as safe Markdown. Neither field can start a new progress line.
func InvalidToolCallLine(name, args string) string {
	preview := func(text string, limit int) string {
		text = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
				return unicode.ReplacementChar
			}
			return r
		}, LimitLine("", text, limit)))
		return text
	}
	name, args = preview(name, 100), preview(args, 600)
	if name == "" {
		name = "（无函数名）"
	}
	// Escape all ASCII punctuation that can introduce Markdown or Feishu
	// markup. The name is not part of the argument code span.
	var label strings.Builder
	for _, r := range name {
		if unicode.IsPunct(r) && r < 128 || strings.ContainsRune("<>+=$|~^`", r) {
			label.WriteByte('\\')
		}
		label.WriteRune(r)
	}
	if args == "" {
		args = "（无参数）"
	}
	// JSON-style escapes also prevent Feishu card extensions and mention
	// tags from being interpreted inside the code span.
	args = LimitLine("", strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(args), 800)
	longest, run := 0, 0
	for _, r := range args {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", longest+1)
	// Reserve space at both ends to avoid merging a delimiter with content.
	if strings.HasPrefix(args, "`") || strings.HasSuffix(args, "`") {
		args = " " + args + " "
	}
	return "❌ " + label.String() + " " + fence + args + fence
}

// Tool activity details are already bounded display labels, not tool payloads.
func ToolActivityLine(name, detail string) string {
	var label string
	switch name {
	case "import_image":
		label = "📥 导入"
	case "get_image":
		label = "🖼 查看"
	case "read_memory":
		return "🧠 查看记忆：" + detail
	case "search_memory":
		return "🧠 搜索记忆：" + detail
	case "read_file":
		label = "🔍 查看"
	case "write_file":
		label = "✏️ 编辑"
	case tools.ExecCommandName:
		return "🛠️ " + detail
	case "shell_handoff":
		return "🚀 启动任务：「" + detail + "」"
	case "query_command":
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
