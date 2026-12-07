package chatcommands

import (
	"time"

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
