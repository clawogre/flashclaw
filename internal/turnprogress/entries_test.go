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

func TestSummaryPreview(t *testing.T) {
	exact := strings.Repeat("山🙂", 50)
	strong := "**" + strings.Repeat("山", 98)
	nested := "**核对 `" + strings.Repeat("a", 94)
	code := "``a ` " + strings.Repeat("x", 94)
	closed := "**已闭合**" + strings.Repeat("x", 93)
	spaces := "_" + strings.Repeat("山", 97) + "  "
	escaped := `\*不是斜体 ` + strings.Repeat("山", 93)
	identifier := "path_with_" + strings.Repeat("x", 90)
	partialCloser := "**" + strings.Repeat("山", 97) + "*"
	partialStrike := "~~" + strings.Repeat("x", 97) + "~"
	closedStrike := "~~" + strings.Repeat("x", 96) + "~~"
	loneTilde := "~" + strings.Repeat("x", 99)
	const link = "[docs](https://example.org/_next/a)"
	linked := link + strings.Repeat("x", 100-len(link))
	strongLink := "**" + link + strings.Repeat("x", 98-len(link))
	const nestedLink = `[**docs**](https://example.org/_next/(v1)\)/a)`
	linkedNested := nestedLink + strings.Repeat("x", 100-len(nestedLink))
	for _, tc := range []struct{ name, text, want string }{
		{"blank", " \r\n\t　\u2028", ""},
		{"title", "\r\n　\u2028检查结果\n后文", "💭 检查结果"},
		{"preserve spaces", "\n    检查  \n后文", "💭     检查  "},
		{"exactly 100 runes", exact + "\n后文", "💭 " + exact},
		{"101 runes", exact + "雪\n后文", "💭 " + exact + "…"},
		{"exact limit leaves Markdown alone", strong + "\n后文", "💭 " + strong},
		{"strong", strong + "其余**", "💭 " + strong + "**…"},
		{"nested code in strong", nested + "继续`**", "💭 " + nested + "`**…"},
		{"two backticks, single literal backtick", code + "x``", "💭 " + code + "``…"},
		{"already closed", closed + "余", "💭 " + closed + "…"},
		{"emphasis before trailing space", spaces + "余_", "💭 " + strings.TrimRight(spaces, " ") + "_  …"},
		{"escaped marker", escaped + "后文", "💭 " + escaped + "…"},
		{"intraword underscores", identifier + "后文", "💭 " + identifier + "…"},
		{"partial strong closer", partialCloser + "*余", "💭 " + partialCloser + "*…"},
		{"partial strikethrough closer", partialStrike + "~after", "💭 " + partialStrike + "~…"},
		{"closed strikethrough", closedStrike + "after", "💭 " + closedStrike + "…"},
		{"lone tilde stays literal", loneTilde + "after", "💭 " + loneTilde + "…"},
		{"link destination is not emphasis", linked + "tail", "💭 " + linked + "…"},
		{"only close the style around the link", strongLink + "tail**", "💭 " + strongLink + "**…"},
		{"link label and balanced destination", linkedNested + "tail", "💭 " + linkedNested + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, SummaryEntry(tc.text))
			if tc.want == "" {
				require.Empty(t, SummaryEntries(tc.text))
				return
			}
			width := TimestampWidth + UTF16Units(tc.want)
			require.Equal(t, []string{tc.want}, SummaryEntriesWithin(tc.text, width))
			require.Empty(t, SummaryEntriesWithin(tc.text, width-1))
		})
	}
}

func TestMemoryActivityLines(t *testing.T) {
	require.Equal(t, "🧠 查看记忆：xx.md,xx/,yy/,yy.md", ToolActivityLine("read_memory", "xx.md,xx/,yy/,yy.md"))
	require.Equal(t, "🧠 搜索记忆：项目最近的决定", ToolActivityLine("search_memory", "项目最近的决定"))
}
