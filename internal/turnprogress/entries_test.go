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
	for _, tc := range []struct{ name, text, want string }{
		{"blank", " \r\n\t　\u2028", ""},
		{"title", "\r\n　\u2028检查结果\n后文", "💭 检查结果"},
		{"preserve spaces", "\n    检查  \n后文", "💭     检查  "},
		{"exactly 100 runes", exact + "\n后文", "💭 " + exact},
		{"101 runes", exact + "雪\n后文", "💭 " + strings.Repeat("山🙂", 49) + "山…"},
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

func TestMemoryAndSummaryActivityIcons(t *testing.T) {
	require.Equal(t, "🧠 读取记忆", ToolActivityLine("read_memory", ""))
	require.Equal(t, "🧠 搜索记忆", ToolActivityLine("search_memory", ""))
	require.Equal(t, "💭 示例", SummaryEntry("示例"))
}
