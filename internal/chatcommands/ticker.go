package chatcommands

import (
	"fmt"
	"iter"
	"strings"
	"time"
	"unicode/utf16"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

func TickerTime(at, now time.Time) string {
	const date = "2006-01-02"
	at = at.In(turnprogress.BeijingLocation)
	if at.Format(date) == now.In(turnprogress.BeijingLocation).Format(date) {
		return at.Format("今天 15:04")
	}
	return at.Format(date + " 15:04")
}

func TickerInterval(interval time.Duration) string {
	if interval%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", interval/time.Minute)
	}
	return fmt.Sprintf("%d 秒", interval/time.Second)
}

// TickerScheduledTime shows seconds where a minute-only label is ambiguous.
func TickerScheduledTime(at, now time.Time, interval time.Duration) string {
	if interval%time.Minute == 0 {
		return TickerTime(at, now)
	}
	return TickerTime(at, now) + at.In(turnprogress.BeijingLocation).Format(":05")
}

// TickerReplyParts splits plain lists at rune boundaries while preserving
// command whitespace. A continuation label keeps all-whitespace parts sendable.
func TickerReplyParts(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		const continuation = "（续）\n"
		prefix := ""
		for len(text) != 0 {
			if turnprogress.UTF16Units(prefix+text) <= conversation.MaxTextUnits {
				yield(prefix + text)
				return
			}
			units := turnprogress.UTF16Units(prefix)
			for i, r := range text {
				units += utf16.RuneLen(r)
				if units > conversation.MaxTextUnits {
					if !yield(prefix + text[:i]) {
						return
					}
					text = text[i:]
					prefix = continuation
					break
				}
			}
		}
	}
}

func AppendTickerCommand(text *strings.Builder, ticker conversation.Ticker) {
	if ticker.Command != nil {
		text.WriteString("\n命令：\n")
		text.WriteString(*ticker.Command)
	}
}
