package feishu

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"flashclaw/internal/config"
	"flashclaw/internal/storage/sqlite"
)

const (
	maxPending     = 128
	maxPerChat     = 32
	maxActiveChats = 32
	maxCompleted   = 4096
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
	inbox  *inbox
	lane   *lane
	scope  sqlite.FeishuScope
}

type messageKey struct{ chat, id string }

type admissionKey struct {
	scope sqlite.FeishuScope
	id    string
}

type completedMessage struct {
	key     admissionKey
	expires time.Time
}

type lane struct {
	waiting  []incoming
	arrived  chan struct{}
	consumed []string // Follow-up IDs stay pinned until the current turn ends.
}

type inbox struct {
	cfg       config.Feishu
	ctx       context.Context
	cancel    context.CancelFunc
	handle    func(context.Context, incoming)
	mu        sync.Mutex
	workers   sync.WaitGroup
	lanes     map[sqlite.FeishuScope]*lane
	seen      map[admissionKey]struct{}
	completed list.List
	pending   int
}

func newInbox(ctx context.Context, cfg config.Feishu, handle func(context.Context, incoming)) *inbox {
	ctx, cancel := context.WithCancel(ctx)
	return &inbox{cfg: cfg, ctx: ctx, cancel: cancel, handle: handle,
		lanes: make(map[sqlite.FeishuScope]*lane), seen: make(map[admissionKey]struct{})}
}

func (q *inbox) submit(ctx context.Context, in incoming) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	q.pruneCompleted(time.Now())
	scope := scopeFor(q.cfg, in)
	key := admissionKey{scope: scope, id: in.id}
	if _, duplicate := q.seen[key]; duplicate {
		return nil
	}
	l := q.lanes[scope]
	if q.pending >= maxPending ||
		(l != nil && len(l.waiting) >= maxPerChat-1) ||
		(l == nil && len(q.lanes) >= maxActiveChats) {
		return errBusy
	}
	q.seen[key] = struct{}{} // Keep every queued or running ID pinned.
	q.pending++
	if l != nil {
		l.waiting = append(l.waiting, in)
		if len(l.waiting) == 1 && in.followUpText() {
			select {
			case l.arrived <- struct{}{}:
			default:
			}
		}
		return nil
	}
	l = &lane{arrived: make(chan struct{}, 1)}
	q.lanes[scope] = l
	q.workers.Add(1)
	go q.run(scope, l, in)
	return nil
}

func (q *inbox) run(scope sqlite.FeishuScope, l *lane, in incoming) {
	defer q.workers.Done()
	for {
		if q.ctx.Err() == nil {
			ctx, cancel := context.WithTimeoutCause(q.ctx, turnTimeout, errTurnTimeout)
			q.handle(queuedTurnContext{Context: ctx, parent: q.ctx, inbox: q, lane: l, scope: scope}, in)
			cancel()
		}
		q.mu.Lock()
		q.pending--
		q.complete(admissionKey{scope: scope, id: in.id})
		for _, id := range l.consumed {
			q.complete(admissionKey{scope: scope, id: id})
		}
		clear(l.consumed)
		l.consumed = l.consumed[:0]
		if len(l.waiting) == 0 {
			delete(q.lanes, scope)
			q.mu.Unlock()
			return
		}
		in = l.pop()
		q.mu.Unlock()
	}
}

// pop and complete run with the admission lock held.
func (l *lane) pop() incoming {
	in := l.waiting[0]
	l.waiting[0] = incoming{}
	l.waiting = l.waiting[1:]
	return in
}

func (q *inbox) complete(key admissionKey) {
	if q.ctx.Err() != nil {
		delete(q.seen, key)
		return
	}
	now := time.Now()
	q.completed.PushBack(completedMessage{key: key, expires: now.Add(redeliveryTTL)})
	q.pruneCompleted(now)
}

// pruneCompleted runs with the admission lock and never removes live IDs.
func (q *inbox) pruneCompleted(now time.Time) {
	for front := q.completed.Front(); front != nil; front = q.completed.Front() {
		entry := front.Value.(completedMessage)
		if q.completed.Len() <= maxCompleted && now.Before(entry.expires) {
			return
		}
		delete(q.seen, entry.key)
		q.completed.Remove(front)
	}
}

func (q *inbox) close() {
	// Serialize cancellation with admission before waiting on the workers.
	q.mu.Lock()
	q.cancel()
	q.mu.Unlock()
	q.workers.Wait()
}
