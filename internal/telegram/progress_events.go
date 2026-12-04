package telegram

import (
	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

func toolRoundTextLine(text string) string {
	return turnprogress.ToolRoundTextLine(text)
}

func silentCompletionLine(reason string) string {
	return turnprogress.LimitLine("💤 ", turnprogress.SingleLine(reason), turnProgressMaxUTF16-len("15:04 "))
}

func compactionProgressLine(event conversation.CompactionProgress) string {
	return turnprogress.CompactionLine(event)
}

func toolActivityLine(name, detail string) string {
	return turnprogress.ToolActivityLine(name, detail)
}

func tickerStopLine(name string) string {
	return turnprogress.TickerStopLine(name)
}
