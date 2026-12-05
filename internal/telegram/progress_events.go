package telegram

import (
	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

func toolRoundTextLine(text string) string {
	return turnprogress.ToolRoundTextLine(text)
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
