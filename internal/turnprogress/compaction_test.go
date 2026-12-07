package turnprogress

import (
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestFormatEstimatedTokens(t *testing.T) {
	for _, tc := range []struct {
		tokens int64
		want   string
	}{
		{0, "0k"},
		{1, "0.001k"},
		{42, "0.042k"},
		{1_000, "1k"},
		{2_234, "2.2k"},
		{200_100, "200.1k"},
	} {
		if got := formatEstimatedTokens(tc.tokens); got != tc.want {
			t.Errorf("%d tokens formatted as %q, want %q", tc.tokens, got, tc.want)
		}
	}
}

func TestCompactionProgressLine(t *testing.T) {
	result := conversation.CompactionResult{BeforeTokens: 233_800, AfterTokens: 695}
	require.Equal(t, "📂 正在压缩上下文 233.8k …", CompactionLine(conversation.CompactionProgress{
		Phase: conversation.CompactionStarted, Result: conversation.CompactionResult{BeforeTokens: result.BeforeTokens},
	}))
	require.Equal(t, "📁 上下文压缩完成 0.695k", CompactionLine(conversation.CompactionProgress{
		Phase: conversation.CompactionCompleted, Result: result,
	}))
}
