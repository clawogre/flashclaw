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

var errTelegramPaced = errors.New("message rate budget for Telegram unavailable before deadline")

type messagePacerKey struct{}

// All of the topic workers in one chat share this state.
type messagePacer struct {
	mu          sync.Mutex
	group       bool
	nextMessage time.Time
	blocked     time.Time
	recent      []time.Time
	reserved    int
	changed     chan struct{} // closed when a reservation shrinks
}

func withMessagePacer(ctx context.Context, group bool) context.Context {
	return context.WithValue(ctx, messagePacerKey{}, &messagePacer{group: group})
}

func messagePacerFrom(ctx context.Context) *messagePacer {
	p, _ := ctx.Value(messagePacerKey{}).(*messagePacer)
	return p
}

func paceTelegramMessage(ctx context.Context, progress bool) error {
	return messagePacerFrom(ctx).pace(ctx, progress, nil, nil)
}

// groupReplySlots owns a portion of the group quota, not scheduled send times.
// Each use still honors the shared spacing and any newer Telegram cooldown.
type groupReplySlots struct {
	p         *messagePacer
	remaining int
}

// paceGroupReply admits the text and reserves room for as many follow-up sends
// as fit now. The caller must release the unused slots on every exit.
func (p *messagePacer) paceGroupReply(ctx context.Context, followUps int) (*groupReplySlots, error) {
	slots := &groupReplySlots{p: p, remaining: followUps}
	if err := p.pace(ctx, false, nil, slots); err != nil {
		return nil, err
	}
	return slots, nil
}

func (s *groupReplySlots) pace(ctx context.Context) error {
	return s.p.pace(ctx, false, s, nil)
}

func (s *groupReplySlots) release() {
	p := s.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if s.remaining != 0 {
		p.releaseSlots(s.remaining)
		s.remaining = 0
	}
}

// releaseSlots runs under p.mu. A waiter may have no useful timer until a
// reservation shrinks; it must re-evaluate against the new shared quota.
func (p *messagePacer) releaseSlots(n int) {
	p.reserved -= n
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func (p *messagePacer) pace(ctx context.Context, progress bool, use, reserve *groupReplySlots) error {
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
		var changed <-chan struct{}
		var heldOnly bool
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
			if use != nil && use.remaining == 0 {
				p.mu.Unlock()
				return errTelegramPaced
			}
			if use == nil && p.reserved > 0 {
				if len(p.recent) >= quota-p.reserved {
					if p.changed == nil {
						p.changed = make(chan struct{})
					}
					changed = p.changed
				}
				quota -= p.reserved
			}
			if quota <= 0 {
				heldOnly = true
			} else if n := len(p.recent); n >= quota {
				if end := p.recent[n-quota].Add(time.Minute); end.After(ready) {
					ready = end
				}
			}
		}
		if !heldOnly && !ready.After(now) {
			// The context may have expired while this worker waited for p.mu.
			if err := ctx.Err(); err != nil {
				p.mu.Unlock()
				return err
			}
			p.nextMessage = now.Add(chatMessageSpacing)
			if p.group {
				p.recent = append(p.recent, now)
				if use != nil {
					use.remaining--
					p.releaseSlots(1)
				}
				if reserve != nil {
					reserve.remaining = min(reserve.remaining, groupMessageQuota-len(p.recent)-p.reserved)
					if deadline, ok := ctx.Deadline(); ok {
						for reserve.remaining > 0 && !now.Add(time.Duration(reserve.remaining)*chatMessageSpacing).Before(deadline) {
							reserve.remaining--
						}
					}
					p.reserved += reserve.remaining
				}
			}
			p.mu.Unlock()
			return nil
		}
		p.mu.Unlock()
		var wake <-chan time.Time
		var timer *time.Timer
		if !heldOnly {
			if deadline, ok := ctx.Deadline(); !ok || ready.Before(deadline) {
				timer = time.NewTimer(time.Until(ready))
				wake = timer.C
			}
		}
		if wake == nil && changed == nil {
			return errTelegramPaced
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return ctx.Err()
		case <-changed:
			if timer != nil {
				timer.Stop()
			}
		case <-wake:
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
