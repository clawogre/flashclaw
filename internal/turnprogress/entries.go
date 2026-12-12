package turnprogress

import (
	"context"
	"fmt"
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
	timestampLayout = "15:04:05 "
	// TimestampWidth is the UTF-16 width every timestamped progress line reserves
	// for its leading "HH:MM:SS " marker. Channels that reserve extra framing
	// (for example a card header) subtract it when computing their body budget.
	TimestampWidth = len(timestampLayout)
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
	return strings.ReplaceAll(conversation.NormalizeReasoningLines(text), "\n", " ")
}

// SummaryEntry returns the first physical entry for a provider summary. Short
// summaries, including multi-line ones, stay in one entry and keep their line
// breaks; only summaries beyond one channel message overflow into the extra
// entries produced by SummaryEntries.
func SummaryEntry(text string) string {
	entries := SummaryEntries(text)
	if len(entries) == 0 {
		return ""
	}
	return entries[0]
}

// SummaryEntries preserves a complete public summary across one or more
// physical progress entries, sized for a channel message with no extra framing
// beyond its timestamp. Channels that reserve additional framing (for example
// a Feishu card header) use SummaryEntriesWithin with the reduced budget so the
// final serialization never clips an entry.
func SummaryEntries(text string) []string {
	return SummaryEntriesWithin(text, MaxUTF16)
}

// SummaryEntriesWithin is SummaryEntries with an explicit total per-message
// UTF-16 budget; the timestamp width is subtracted internally. The first entry
// keeps as many whole lines as fit, retaining line breaks including internal
// blank paragraph breaks. Overflow lines start a new entry. A single line
// longer than the budget is hard-split on UTF-16 units without dropping
// boundary whitespace. Every entry, once the channel prepends its timestamp
// and any framing covered by the budget, stays within that budget.
func SummaryEntriesWithin(text string, budget int) []string {
	text = conversation.NormalizeReasoningLines(text)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	// budget is the total UTF-16 width of the finished line including the
	// timestamp the channel prepends; entries exclude that timestamp, so reserve
	// its width here. Feishu passes the budget left after its card header.
	if budget < TimestampWidth+UTF16Units(summaryPrefix)+1 {
		return nil
	}
	entryBudget := budget - TimestampWidth
	var entries []string
	var cur strings.Builder
	curUnits := 0
	flush := func() {
		if cur.Len() != 0 {
			entries = append(entries, cur.String())
			cur.Reset()
			curUnits = 0
		}
	}
	appendLine := func(line string, units int) {
		if cur.Len() == 0 {
			cur.WriteString(summaryPrefix)
			curUnits += prefixUnits
		} else {
			cur.WriteByte('\n')
			curUnits++
		}
		cur.WriteString(line)
		curUnits += units
	}
	// Each physical source line is measured exactly once. An over-long line is
	// sliced in one forward pass and all of its pieces are consumed before the
	// next line, so total work stays linear in the summary length instead of
	// rescanning the remaining text for every piece.
	// Only the wholly blank input is ignored above. Every internal line, even
	// an empty or whitespace-only paragraph break, is retained verbatim.
	for line := range strings.SplitSeq(text, "\n") {
		units, pieces, ok := splitUTF16LineAll(line, entryBudget-prefixUnits)
		if !ok {
			// The budget cannot hold the first character; entryBudget is at
			// least prefixUnits+1 here, so this is unreachable today. Keep the
			// content rather than dropping it silently.
			units, pieces = UTF16Units(line), nil
		}
		if pieces == nil {
			// The whole line fits one entry: append it, or seal the current
			// entry and retry it alone on a fresh one.
			if cur.Len() != 0 && curUnits+1+units > entryBudget {
				flush()
			}
			appendLine(line, units)
			continue
		}
		// A line longer than one entry: seal what is queued so far, then emit
		// each piece as its own entry.
		flush()
		for _, piece := range pieces {
			appendLine(piece.text, piece.units)
			flush()
		}
	}
	flush()
	return entries
}

const summaryPrefix = "🧠 "

var prefixUnits = UTF16Units(summaryPrefix)

type utf16Piece struct {
	text  string
	units int
}

// splitUTF16LineAll measures line in UTF-16 units. When line fits in budget it
// returns the measurement and no pieces. Otherwise it slices line in a single
// forward pass into pieces that each fit budget, never splitting inside a
// surrogate pair and never trimming whitespace at a cut. The pieces joined
// back together equal line byte for byte.
// It reports ok=false when the budget cannot hold even the first character.
func splitUTF16LineAll(line string, budget int) (units int, pieces []utf16Piece, ok bool) {
	start := 0 // byte offset of the current piece
	for i, r := range line {
		size := utf16.RuneLen(r)
		if units+size > budget {
			if i == start {
				return 0, nil, false
			}
			pieces = append(pieces, utf16Piece{line[start:i], units})
			start, units = i, 0
		}
		units += size
	}
	if pieces == nil {
		return units, nil, true
	}
	return 0, append(pieces, utf16Piece{line[start:], units}), true
}

// splitUTF16Line returns the first piece that fits budget and the rest of line.
func splitUTF16Line(line string, budget int) (chunk, rest string) {
	_, pieces, ok := splitUTF16LineAll(line, budget)
	switch {
	case !ok:
		return "", line
	case pieces == nil:
		return line, ""
	}
	return pieces[0].text, line[len(pieces[0].text):]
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
