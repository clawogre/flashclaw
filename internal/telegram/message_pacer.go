package telegram

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"

	"github.com/go-telegram/bot"
)

// See https://core.telegram.org/bots/faq#my-bot-is-hitting-limits-how-do-i-avoid-this.
// Count edits and explicit fallback attempts conservatively alongside sends.
const (
	chatMessageSpacing = time.Second
	groupMessageQuota  = 20
	groupProgressQuota = 16 // Leave four slots for final replies.
)

var errTelegramPaced = errors.New("Telegram message rate budget unavailable before deadline")

type messagePacerKey struct{}

// A run serves one chat. All of its topic workers share this state.
type messagePacer struct {
	mu          sync.Mutex
	group       bool
	nextMessage time.Time
	blocked     time.Time
	recent      []time.Time
}

func withMessagePacer(ctx context.Context, group bool) context.Context {
	return context.WithValue(ctx, messagePacerKey{}, &messagePacer{group: group})
}

func messagePacerFrom(ctx context.Context) *messagePacer {
	p, _ := ctx.Value(messagePacerKey{}).(*messagePacer)
	return p
}

func paceTelegramMessage(ctx context.Context, progress bool) error {
	p := messagePacerFrom(ctx)
	if p == nil {
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p.mu.Lock()
		now := time.Now()
		ready := p.nextMessage
		if p.blocked.After(ready) {
			ready = p.blocked
		}
		if p.group {
			i := 0
			for i < len(p.recent) && !p.recent[i].Add(time.Minute).After(now) {
				i++
			}
			p.recent = p.recent[i:]
			quota := groupMessageQuota
			if progress {
				quota = groupProgressQuota
			}
			if n := len(p.recent); n >= quota {
				if end := p.recent[n-quota].Add(time.Minute); end.After(ready) {
					ready = end
				}
			}
		}
		if !ready.After(now) {
			p.nextMessage = now.Add(chatMessageSpacing)
			if p.group {
				p.recent = append(p.recent, now)
			}
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		if deadline, ok := ctx.Deadline(); ok && !ready.Before(deadline) {
			return errTelegramPaced
		}
		timer := time.NewTimer(time.Until(ready))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
			// A different topic may have used the slot or learned a new cooldown.
		}
	}
}

func telegramStatusAllowed(ctx context.Context) bool {
	if p := messagePacerFrom(ctx); p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.blocked.After(time.Now())
	}
	return true
}

// Reacting and typing do not consume message slots, but an explicit 429 from
// either also tells all topic workers to stop issuing outbound calls for now.
func noteTelegramThrottle(ctx context.Context, err error) bool {
	var limited *bot.TooManyRequestsError
	if !errors.As(err, &limited) {
		return false
	}
	if p := messagePacerFrom(ctx); p != nil {
		seconds := min(int64(math.MaxInt64/time.Second), int64(max(1, limited.RetryAfter)))
		until := time.Now().Add(time.Duration(seconds) * time.Second)
		p.mu.Lock()
		if until.After(p.blocked) {
			p.blocked = until
		}
		p.mu.Unlock()
	}
	return true
}
