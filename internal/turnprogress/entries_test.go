package turnprogress

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWaitForActivityLine(t *testing.T) {
	for _, tc := range []struct{ seconds, want string }{
		{"1", "⏳ 等待 1秒"},
		{"15", "⏳ 等待 15秒"},
		{"59", "⏳ 等待 59秒"},
		{"60", "⏳ 等待 1分"},
		{"90", "⏳ 等待 1分30秒"},
		{"3600", "⏳ 等待 60分"},
	} {
		t.Run(tc.seconds, func(t *testing.T) {
			require.Equal(t, tc.want, ToolActivityLine("wait_for", tc.seconds))
		})
	}
}

func TestSummaryEntriesKeepsShortMultiLineTextInOneEntry(t *testing.T) {
	// A normal multi-line summary stays in one entry so channels coalesce it
	// into the message/card they already publish, instead of opening a new
	// physical message for every line. Internal line breaks and Markdown hard
	// breaks (trailing spaces) are preserved verbatim.
	summary := " \n \t\r\n　先看 **输入** `source.go` 🙂  \r\n  保留第二行 "
	entries := SummaryEntries(summary)
	require.Len(t, entries, 1)
	require.Equal(t, "🧠 先看 **输入** `source.go` 🙂  \n  保留第二行", entries[0])
	require.Equal(t, entries[0], SummaryEntry(summary))

	// A wholly blank or whitespace-only input yields nothing.
	require.Nil(t, SummaryEntries("\n\r\n \t　"))
}

func TestSummaryEntriesPreservesInternalBlankLines(t *testing.T) {
	// Internal blank paragraph breaks are content: only the wholly blank input
	// is ignored, so a non-empty summary keeps its empty lines verbatim.
	for _, summary := range []string{
		"第一段\n\n第二段",
		"a\n\nb\n\nc",
		"开头\n\n\n多个空行\n结尾",
	} {
		entries := SummaryEntries(summary)
		require.Len(t, entries, 1, "short summary must stay one entry: %q", summary)
		rebuilt := strings.TrimPrefix(entries[0], summaryPrefix)
		require.Equal(t, summary, rebuilt, "internal blank lines must round-trip")
	}
}

func TestSplitUTF16LineKeepsBoundaryWhitespace(t *testing.T) {
	// A hard split lands right before a run of spaces, so they lead the
	// continuation chunk. The old implementation trimmed that leading
	// whitespace and rewrote the source; it must survive verbatim.
	runes := append([]rune(strings.Repeat("甲", 10)), append([]rune(strings.Repeat(" ", 8)), []rune(strings.Repeat("乙", 10))...)...)
	line := string(runes)
	const budget = 10 // cut right after the 甲 run, so all spaces head the continuation
	chunk, rest := splitUTF16Line(line, budget)
	require.Equal(t, strings.Repeat("甲", 10), chunk)
	// Budget is UTF-16 units, not a byte offset; the cut is on a rune boundary
	// and the continuation retains its leading whitespace verbatim.
	wantRest := strings.Repeat(" ", 8) + strings.Repeat("乙", 10)
	require.Equal(t, wantRest, rest, "continuation keeps its leading whitespace verbatim")
	// The old implementation trimmed these leading spaces and rewrote the source.
	require.True(t, strings.HasPrefix(rest, strings.Repeat(" ", 8)))
	require.Equal(t, line, chunk+rest, "hard split must not rewrite any byte")
}

func TestSummaryEntriesPreservesLongTextAcrossOverflowEntries(t *testing.T) {
	head := strings.Repeat("甲", 100)
	// The distinct suffix proves the tail is not clipped at the single-message
	// budget, including after a hard split inside one over-long physical line.
	tail := strings.Repeat("乙", 5000) + "末尾"
	// An internal blank line between the two physical lines must also survive.
	summary := head + "\n\n" + tail

	entries := SummaryEntries(summary)
	require.GreaterOrEqual(t, len(entries), 2)
	for _, entry := range entries {
		require.True(t, strings.HasPrefix(entry, summaryPrefix))
		// Once the channel prepends its timestamp, the entry must still fit in
		// one Telegram/Feishu message budget.
		require.LessOrEqual(t, UTF16Units(timestampLayout)+UTF16Units(entry), MaxUTF16)
	}
	require.Contains(t, entries[0], head)
	require.True(t, strings.HasSuffix(entries[len(entries)-1], "末尾"))

	// Strip each entry's prefix and rejoin on the entry boundary. The split
	// only ever breaks at a source line break or hard-splits one physical line,
	// and a hard split restores its separating "\n" here, so the result must be
	// the source text exactly. Comparing without deleting newlines proves both
	// that every rune survives in order and that the internal blank line
	// between head and tail was not dropped.
	var visible strings.Builder
	for i, entry := range entries {
		if i > 0 {
			visible.WriteByte('\n')
		}
		visible.WriteString(strings.TrimPrefix(entry, summaryPrefix))
	}
	require.Equal(t, summary, visible.String())
}
