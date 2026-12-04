package feishu

import (
	"context"
	"errors"
	"sync"
	"time"
)

const (
	maxPending     = 128
	maxPerChat     = 32
	maxActiveChats = 32
	maxSeen        = 4096
	redeliveryTTL  = time.Hour
	turnTimeout    = 10 * time.Minute
)

var (
	errBusy        = errors.New("the Feishu message queue is full")
	errTurnTimeout = errors.New("feishu turn timed out")
)

// queuedTurnContext identifies the queue-owned timeout and its live parent.
type queuedTurnContext struct {
	context.Context
	parent context.Context
}

type messageKey struct{ chat, id string }

type lane struct {
	waiting []incoming
}

type inbox struct {
	ctx     context.Context
	cancel  context.CancelFunc
	handle  func(context.Context, incoming)
	mu      sync.Mutex
	workers sync.WaitGroup
	lanes   map[string]*lane
	seen    map[messageKey]time.Time
	pending int
}

func newInbox(ctx context.Context, handle func(context.Context, incoming)) *inbox {
	ctx, cancel := context.WithCancel(ctx)
	return &inbox{ctx: ctx, cancel: cancel, handle: handle,
		lanes: make(map[string]*lane), seen: make(map[messageKey]time.Time)}
}

func (q *inbox) submit(in incoming) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return q.ctx.Err()
	}
	now := time.Now()
	for id, expiry := range q.seen {
		if !expiry.IsZero() && !now.Before(expiry) {
			delete(q.seen, id)
		}
	}
	key := messageKey{in.chat, in.id}
	if _, duplicate := q.seen[key]; duplicate {
		return nil
	}
	l := q.lanes[in.chat]
	if q.pending >= maxPending || len(q.seen) >= maxSeen ||
		(l != nil && len(l.waiting) >= maxPerChat-1) ||
		(l == nil && len(q.lanes) >= maxActiveChats) {
		return errBusy
	}
	q.seen[key] = time.Time{} // Keep every queued or running ID pinned.
	q.pending++
	if l != nil {
		l.waiting = append(l.waiting, in)
		return nil
	}
	l = new(lane)
	q.lanes[in.chat] = l
	q.workers.Add(1)
	go q.run(l, in)
	return nil
}

func (q *inbox) run(l *lane, in incoming) {
	defer q.workers.Done()
	for {
		if q.ctx.Err() == nil {
			ctx, cancel := context.WithTimeoutCause(q.ctx, turnTimeout, errTurnTimeout)
			q.handle(queuedTurnContext{Context: ctx, parent: q.ctx}, in)
			cancel()
		}
		q.mu.Lock()
		q.pending--
		q.seen[messageKey{in.chat, in.id}] = time.Now().Add(redeliveryTTL)
		if len(l.waiting) == 0 {
			delete(q.lanes, in.chat)
			q.mu.Unlock()
			return
		}
		in = l.waiting[0]
		l.waiting[0] = incoming{}
		l.waiting = l.waiting[1:]
		q.mu.Unlock()
	}
}

func (q *inbox) close() {
	// Serialize cancellation with admission before waiting on the workers.
	q.mu.Lock()
	q.cancel()
	q.mu.Unlock()
	q.workers.Wait()
}
