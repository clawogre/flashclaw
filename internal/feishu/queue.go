package feishu

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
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
	scope  feishuScope
}

type messageKey struct{ chat, id string }

type admissionKey struct {
	scope feishuScope
	id    string
}

type completedMessage struct {
	key     admissionKey
	expires time.Time
}

type laneWork struct {
	message incoming
	timer   *tickerWake
	shell   *feishuMapping
}

type lane struct {
	active     string
	started    time.Time
	waiting    []laneWork
	shell      *feishuMapping
	shellAhead int         // Ordinary entries ahead of the standalone wake; -1 while it runs.
	timer      *tickerWake // The lane pins one wake from admission through completion.
	arrived    chan struct{}
	consumed   []string // Follow-up IDs stay pinned until the current turn ends.
}

type inbox struct {
	cfg       config.Feishu
	ctx       context.Context
	cancel    context.CancelFunc
	handle    func(context.Context, incoming)
	questions *questions
	debug     func(context.Context, incoming, string)
	debugging map[feishuScope]bool
	// Set before use. The handler must rebind the exact mapping before claiming.
	handleTimer func(context.Context, tickerWake)
	handleShell func(context.Context, feishuMapping)
	mu          sync.Mutex
	workers     sync.WaitGroup
	lanes       map[feishuScope]*lane
	seen        map[admissionKey]struct{}
	completed   list.List
	pending     int
}

func newInbox(ctx context.Context, cfg config.Feishu, handle func(context.Context, incoming)) *inbox {
	ctx, cancel := context.WithCancel(ctx)
	return &inbox{cfg: cfg, ctx: ctx, cancel: cancel, handle: handle,
		debugging: make(map[feishuScope]bool), lanes: make(map[feishuScope]*lane), seen: make(map[admissionKey]struct{})}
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
	if in.text == "" && in.unresolvedFileQuote() && q.questions != nil && q.questions.separateText(scope, in) {
		// A mention-only reply to a known card is neither an answer nor a file.
		return nil
	}
	key := admissionKey{scope: scope, id: in.id}
	if _, duplicate := q.seen[key]; duplicate {
		return nil
	}
	if in.command == chatcommands.Debug && q.debug != nil {
		return q.submitDebug(in, key)
	}
	if q.full(q.lanes[scope]) {
		return errBusy
	}
	q.seen[key] = struct{}{} // Keep every queued or running ID pinned.
	q.enqueue(scope, laneWork{message: in})
	return nil
}

func (q *inbox) tryAdmitTimer(ctx context.Context, wake tickerWake) bool {
	if !q.mu.TryLock() {
		return false
	}
	defer q.mu.Unlock()
	if q.handleTimer == nil || q.ctx.Err() != nil || ctx.Err() != nil ||
		!wake.mapping.Valid() || !allowsScope(q.cfg, wake.mapping.Scope) {
		return false
	}
	scope := wake.mapping.Scope
	l := q.lanes[scope]
	if l != nil && l.timer != nil {
		return l.timer.mapping == wake.mapping
	}
	if q.full(l) {
		return false
	}
	for _, other := range q.lanes {
		if other.timer != nil && other.timer.mapping.Key == wake.mapping.Key {
			return false
		}
	}
	q.enqueue(scope, laneWork{timer: &wake})
	return true
}

func (q *inbox) tryAdmitShellCompletion(ctx context.Context, mapping feishuMapping) bool {
	if !q.mu.TryLock() {
		return false
	}
	defer q.mu.Unlock()
	if q.handleShell == nil || q.ctx.Err() != nil || ctx.Err() != nil ||
		!mapping.Valid() || !allowsScope(q.cfg, mapping.Scope) {
		return false
	}
	l := q.lanes[mapping.Scope]
	if l != nil && l.shell != nil {
		return *l.shell == mapping
	}
	if q.full(l) {
		return false
	}
	q.enqueue(mapping.Scope, laneWork{shell: &mapping})
	return true
}

// full and enqueue run with the admission lock held.
func (q *inbox) full(l *lane) bool {
	return q.pending >= maxPending ||
		(l != nil && l.waitCount() >= maxPerChat-1) ||
		(l == nil && len(q.lanes) >= maxActiveChats)
}

func (q *inbox) enqueue(scope feishuScope, work laneWork) {
	q.pending++
	l := q.lanes[scope]
	if l != nil {
		if work.shell != nil {
			// A wake keeps its turn between workers, not a place in the user input queue.
			l.shell, l.shellAhead = work.shell, len(l.waiting)
			return
		}
		l.waiting = append(l.waiting, work)
		if work.timer != nil {
			l.timer = work.timer
		}
		if work.message.command != "" || len(l.waiting) == 1 &&
			(work.timer != nil || work.message.questionClick != nil || work.followUpText() || work.message.unresolvedFileQuote()) {
			select {
			case l.arrived <- struct{}{}:
			default:
			}
		}
		return
	}
	l = &lane{active: work.kind(), started: time.Now(), arrived: make(chan struct{}, 1), timer: work.timer, shell: work.shell, shellAhead: -1}
	q.lanes[scope] = l
	q.workers.Add(1)
	go q.run(scope, l, work)
}

func (q *inbox) run(scope feishuScope, l *lane, work laneWork) {
	defer q.workers.Done()
	for {
		if q.ctx.Err() == nil {
			ctx, cancel := context.WithTimeoutCause(q.ctx, turnTimeout, errTurnTimeout)
			turn := queuedTurnContext{Context: ctx, parent: q.ctx, inbox: q, lane: l, scope: scope}
			if work.timer != nil {
				q.mu.Lock()
				allowed := allowsScope(q.cfg, scope)
				q.mu.Unlock()
				if allowed && ctx.Err() == nil {
					q.handleTimer(turn, *work.timer)
				}
			} else if work.shell != nil {
				q.handleShell(turn, *work.shell)
			} else {
				in := work.message
				if q.questions == nil || in.command != "" ||
					q.questions.route(turn, scope, &in) {
					q.handle(turn, in)
				}
			}
			cancel()
		}
		q.mu.Lock()
		q.pending--
		if work.timer != nil {
			l.timer = nil
		} else if work.shell != nil {
			l.shell = nil
		} else if work.message.questionClick == nil {
			q.complete(admissionKey{scope: scope, id: work.message.id})
		}
		for _, id := range l.consumed {
			q.complete(admissionKey{scope: scope, id: id})
		}
		clear(l.consumed)
		l.consumed = l.consumed[:0]
		switch {
		case l.shell != nil && l.shellAhead == 0:
			work = laneWork{shell: l.shell}
			l.shellAhead = -1
		case len(l.waiting) > 0:
			work = l.pop()
		default:
			delete(q.lanes, scope)
			q.mu.Unlock()
			return
		}
		l.active, l.started = work.kind(), time.Now()
		q.mu.Unlock()
	}
}

// waitCount, pop and complete run with the admission lock held.
func (l *lane) waitCount() int {
	if l.shell != nil && l.shellAhead >= 0 {
		return len(l.waiting) + 1
	}
	return len(l.waiting)
}

func (l *lane) pop() laneWork {
	if l.shellAhead > 0 {
		l.shellAhead--
	}
	work := l.waiting[0]
	l.waiting[0] = laneWork{}
	l.waiting = l.waiting[1:]
	return work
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
