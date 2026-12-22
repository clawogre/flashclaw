// Package chatcommands shares channel-independent command names and menu content.
package chatcommands

import (
	"strings"
	"unicode"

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

// OutOfBand reports non-reset platform operations that can run alongside inference.
// New is a generation boundary and Compact belongs to the input batch.
func (n Name) OutOfBand() bool {
	return n == Models || n == Providers || n == Tickers
}

// Parse matches a complete slash-command token at the start of the text after
// channel-specific bot mentions have been handled. Arguments are optional.
func Parse(text string) (Name, string) {
	token, args := SplitToken(text)
	name, ok := strings.CutPrefix(token, "/")
	if !ok {
		return "", ""
	}
	switch Name(name) {
	case ModelAlias:
		return Models, args
	case New, Compact, Tickers, Models, Providers, Debug:
		return Name(name), args
	default:
		return "", ""
	}
}

// SplitToken separates the first whitespace-delimited token from its tail.
func SplitToken(text string) (string, string) {
	text = strings.TrimSpace(text)
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		return text[:i], strings.TrimSpace(text[i:])
	}
	return text, ""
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
