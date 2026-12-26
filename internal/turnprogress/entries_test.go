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
	spaces := "__" + strings.Repeat("山", 96) + "  "
	escaped := `\**` + strings.Repeat("山", 97)
	identifier := "path__with__" + strings.Repeat("x", 88)
	partialCloser := "**" + strings.Repeat("山", 97) + "*"
	codeWithStars := "`**" + strings.Repeat("x", 97)
	italic := "*" + strings.Repeat("x", 99)
	underscoreItalic := "_" + strings.Repeat("x", 99)
	strike := "~~" + strings.Repeat("x", 98)
	const linkStart = "[docs](https://example.org/_"
	link := linkStart + strings.Repeat("x", 100-len(linkStart))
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
		{"underscore bold before trailing space", spaces + "余__", "💭 " + strings.TrimRight(spaces, " ") + "__  …"},
		{"escaped marker", escaped + "后文", "💭 " + escaped + "…"},
		{"intraword underscores", identifier + "后文", "💭 " + identifier + "…"},
		{"partial strong closer", partialCloser + "*余", "💭 " + partialCloser + "*…"},
		{"stars inside code stay literal", codeWithStars + "x`", "💭 " + codeWithStars + "`…"},
		{"single star does not open bold", italic + "余*", "💭 " + italic + "…"},
		{"single underscore does not open bold", underscoreItalic + "余_", "💭 " + underscoreItalic + "…"},
		{"strikethrough is not repaired", strike + "余~~", "💭 " + strike + "…"},
		{"link is not repaired", link + "余)", "💭 " + link + "…"},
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
