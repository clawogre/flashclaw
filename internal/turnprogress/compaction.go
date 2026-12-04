package turnprogress

import (
	"strconv"
	"strings"

	"flashclaw/internal/conversation"
)

// CompactionLine formats the public start and completion notices.
func CompactionLine(event conversation.CompactionProgress) string {
	switch event.Phase {
	case conversation.CompactionStarted:
		return "📂 正在压缩上下文 " + formatEstimatedTokens(event.Result.BeforeTokens) + " …"
	case conversation.CompactionCompleted:
		return "📁 上下文压缩完成 " + formatEstimatedTokens(event.Result.AfterTokens)
	default:
		return ""
	}
}

func formatEstimatedTokens(tokens int64) string {
	precision := 1
	if tokens < 1_000 {
		precision = 3
	}
	inThousands := strconv.FormatFloat(float64(tokens)/1_000, 'f', precision, 64)
	return strings.TrimRight(strings.TrimRight(inThousands, "0"), ".") + "k"
}
