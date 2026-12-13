package telegram

import (
	"context"
	"sync"
)

type telegramRequestObservationKey struct{}

// telegramRequestObservation belongs to one queue submission. Each retry of
// that operation crosses the same SDK boundary; a replacement owns its own
// observer. Cancellation and entry share a gate so a terminal zero cannot be
// followed by a late attempt.
type telegramRequestObservation struct {
	mu        sync.Mutex
	attempts  int
	sealed    bool
	onAttempt func(int)
}

func observeTelegramRequest(ctx context.Context, onAttempt func(int)) (context.Context, *telegramRequestObservation) {
	observation := &telegramRequestObservation{onAttempt: onAttempt}
	return context.WithValue(ctx, telegramRequestObservationKey{}, observation), observation
}

func (o *telegramRequestObservation) begin() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sealed {
		return false
	}
	o.attempts++
	if o.onAttempt != nil {
		o.onAttempt(o.attempts)
	}
	return true
}

func (o *telegramRequestObservation) seal() {
	o.mu.Lock()
	o.sealed = true
	o.mu.Unlock()
}

// Count is final after the queue call returns.
func (o *telegramRequestObservation) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.attempts
}
