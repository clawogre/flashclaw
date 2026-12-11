package turnprogress

import (
	"fmt"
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
	require.Equal(t, "🧠  \n \t\n　先看 **输入** `source.go` 🙂  \n  保留第二行 ", entries[0])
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

	// The first entry is sealed only when tail no longer fits, so it ends
	// with head and the blank line that follows it: the paragraph break
	// survives in the overflow case instead of being dropped.
	require.Equal(t, summaryPrefix+head+"\n", entries[0])

	// tail is one physical line, so it is hard-split into several entries and
	// no entry boundary corresponds to a source line break. Rejoining with
	// newlines would therefore invent characters; concatenate the remainder
	// instead and it must reproduce tail byte for byte, proving that no part
	// of the over-long line is clipped or reordered by the split.
	var rest strings.Builder
	for _, entry := range entries[1:] {
		rest.WriteString(strings.TrimPrefix(entry, summaryPrefix))
	}
	require.Equal(t, tail, rest.String())
}

// BenchmarkSummaryEntriesSingleLongLine checks that splitting one over-long
// physical line stays linear in its length. Rescanning the remaining text for
// every piece would make the per-byte cost grow with the number of pieces.
func BenchmarkSummaryEntriesSingleLongLine(b *testing.B) {
	for _, units := range []int{64 << 10, 256 << 10, 1 << 20} {
		line := strings.Repeat("甲", units)
		b.Run(fmt.Sprintf("units=%dK", units>>10), func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			b.ReportAllocs()
			for range b.N {
				entries := SummaryEntries(line)
				if last := entries[len(entries)-1]; UTF16Units(last) > MaxUTF16 {
					b.Fatalf("entry exceeds the budget: %d units", UTF16Units(last))
				}
			}
		})
	}
}
