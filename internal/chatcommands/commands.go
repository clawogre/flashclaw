// Package chatcommands shares channel-independent command names and menu content.
package chatcommands

import (
	"strings"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

type Name string

const (
	New        Name = "new"
	Compact    Name = "compact"
	Tickers    Name = "tickers"
	Models     Name = "models"
	Providers  Name = "providers"
	Debug           = "debug"
	ModelAlias      = "model"
)

func Parse(text string) Name {
	switch name := Name(strings.TrimPrefix(text, "/")); {
	case !strings.HasPrefix(text, "/"):
		return ""
	case name == ModelAlias:
		return Models
	case name == New || name == Compact || name == Tickers || name == Models || name == Providers || name == Debug:
		return name
	default:
		return ""
	}
}

func CompactionReceipt(result conversation.CompactionResult) string {
	switch result.Outcome {
	case conversation.CompactionNoRawTurns:
		return "没有待压缩的原始对话。"
	case conversation.CompactionNoSavings:
		return "压缩未能缩短上下文，已保留原样。"
	case conversation.CompactionApplied:
		return turnprogress.CompactionLine(conversation.CompactionProgress{Phase: conversation.CompactionCompleted, Result: result})
	default:
		return ""
	}
}
