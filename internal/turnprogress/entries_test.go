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

	// Blank or whitespace-only source lines never become entries.
	require.Nil(t, SummaryEntries("\n\r\n \t　"))
}

func TestSummaryEntriesPreservesLongTextAcrossOverflowEntries(t *testing.T) {
	head := strings.Repeat("甲", 100)
	// The distinct suffix proves the tail is not clipped at the single-message
	// budget, including after a hard split inside one over-long physical line.
	tail := strings.Repeat("乙", 5000) + "末尾"
	summary := head + "\n" + tail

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

	// Every source rune survives, in order, across the overflow entries.
	var visible strings.Builder
	for _, entry := range entries {
		visible.WriteString(strings.TrimPrefix(entry, summaryPrefix))
	}
	require.Equal(t, head+tail, strings.ReplaceAll(visible.String(), "\n", ""))
}
