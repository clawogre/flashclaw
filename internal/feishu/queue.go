package feishu

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
)

const (
	maxPending     = 128
	maxPerChat     = 32
	maxActiveChats = 32
	maxCompleted   = 4096
	redeliveryTTL  = time.Hour
)

var errBusy = errors.New("the Feishu message queue is full")
var errIncognitoResetNotSaved = errors.New("incognito reset was not saved")

// queuedTurnContext carries lane ownership and recovery state for the turn.
type queuedTurnContext struct {
	compactBatch *[]incoming
	downloads    *inboundfiles.Scope
	context.Context
	inbox    *inbox
	lane     *lane
	scope    feishuScope
	recovery *laneRecovery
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
	generation uint64
	message    incoming
	timer      *tickerWake
	shell      *feishuMapping
	restart    bool
}

// A wake preserves its admission order between turns, without occupying a
// position in the input prefix that the active turn may detach.
type scheduledWake struct {
	work  laneWork
	ahead int
}

type lane struct {
	generation uint64
	cancelTurn context.CancelFunc
	held       bool
	debug      laneDebug
	waiting    []laneWork
	shell      *feishuMapping
	wakes      []scheduledWake
	timer      *tickerWake // The lane pins one wake from admission through completion.
	arrived    chan struct{}
	consumed   []string // Follow-up IDs stay pinned until the current turn ends.
}

type inbox struct {
	downloads        map[feishuScope]*inboundfiles.Scope
	fetchFile        func(context.Context, feishuScope, incoming, int) (string, error)
	journal          func(feishuScope) sqlite.PendingInbox
	resetStoreFailed map[feishuScope]bool
	restoreReady     <-chan struct{}
	cfg              config.Feishu
	ctx              context.Context
	cancel           context.CancelFunc
	handle           func(context.Context, incoming)
	control          func(context.Context, incoming)
	controls         map[feishuScope][]incoming
	questions        *questions
	debug            func(context.Context, incoming, debugSnapshot)
	recent           map[feishuScope]laneDebug
	debugging        map[feishuScope]bool
	// Set before use. The handler must rebind the exact mapping before claiming.
	handleTimer func(context.Context, tickerWake)
	handleShell func(context.Context, feishuMapping)
	restartBot  *bot
	intake      context.Context
	observeStop func()
	capacity    chan struct{}
	mu          sync.Mutex
	workers     sync.WaitGroup
	lanes       map[feishuScope]*lane
	seen        map[admissionKey]struct{}
	completed   list.List
	pending     int
	logSequence atomic.Uint64
}

func newInbox(ctx context.Context, cfg config.Feishu, handle func(context.Context, incoming)) *inbox {
	ctx, cancel := context.WithCancel(ctx)
	return &inbox{cfg: cfg, ctx: ctx, intake: ctx, cancel: cancel, handle: handle, capacity: make(chan struct{}, 1),
		controls: make(map[feishuScope][]incoming), recent: make(map[feishuScope]laneDebug), debugging: make(map[feishuScope]bool), lanes: make(map[feishuScope]*lane), seen: make(map[admissionKey]struct{})}
}

type queuedMessageEvent struct {
	scope              feishuScope
	id, stage, outcome string
	at                 time.Time
	seq                uint64
	details            []zap.Field
}

// messageEvent snapshots the decision without calling the log sink. The
// sequence preserves inbox order when workers write concurrently after unlock.
func (q *inbox) messageEvent(scope feishuScope, id, stage, outcome string, details ...zap.Field) queuedMessageEvent {
	if id == "" {
		return queuedMessageEvent{}
	}
	return queuedMessageEvent{scope: scope, id: id, stage: stage, outcome: outcome,
		at: time.Now(), seq: q.logSequence.Add(1), details: details}
}

func (e queuedMessageEvent) write(ctx context.Context) {
	if e.id == "" {
		return
	}
	fields := []zap.Field{zap.String("app_id", e.scope.AppID), zap.String("chat_id", e.scope.ChatID),
		zap.String("chat_kind", e.scope.ChatKind), zap.String("message_id", e.id), zap.String("stage", e.stage), zap.String("outcome", e.outcome),
		zap.Time("event_at", e.at), zap.Uint64("queue_seq", e.seq)}
	servicelog.Debug(ctx, "Feishu message queue", append(fields, e.details...)...)
}

func (q *inbox) submit(ctx context.Context, in incoming) error {
	var event queuedMessageEvent
	q.mu.Lock()
	defer func() {
		q.mu.Unlock()
		event.write(q.ctx)
	}()
	scope := scopeFor(q.cfg, in)
	if err := q.intake.Err(); err != nil {
		event = q.messageEvent(scope, in.id, "admission", "rejected", zap.String("reason", "intake_stopped"), zap.Error(err))
		return err
	}
	if err := q.ctx.Err(); err != nil {
		event = q.messageEvent(scope, in.id, "admission", "rejected", zap.String("reason", "worker_stopped"), zap.Error(err))
		return err
	}
	if err := ctx.Err(); err != nil {
		event = q.messageEvent(scope, in.id, "admission", "rejected", zap.String("reason", "request_ended"), zap.Error(err))
		return err
	}
	q.pruneCompleted(time.Now())
	key := admissionKey{scope: scope, id: in.id}
	if _, duplicate := q.seen[key]; duplicate {
		event = q.messageEvent(scope, in.id, "admission", "duplicate_skipped")
		return nil
	}
	if in.command == chatcommands.Debug && q.debug != nil {
		return q.submitDebug(in, key)
	}
	if in.command.OutOfBand() && q.control != nil {
		if !(bot{cfg: q.cfg}).authorizes(scope) || (!in.privateAuthorized && !in.group) {
			return nil
		}
		pending, running := q.controls[scope]
		if len(pending) >= maxPerChat || (!running && len(q.controls) >= maxActiveChats) {
			return errBusy
		}
		q.seen[key] = struct{}{}
		q.controls[scope] = append(pending, in)
		event = q.messageEvent(scope, in.id, "admission", "control")
		if !running {
			q.workers.Go(func() { q.runControls(scope) })
		}
		return nil
	}
	l := q.lanes[scope]
	reset := in.command == chatcommands.New && (in.privateAuthorized || in.group) && (bot{cfg: q.cfg}).authorizes(scope)
	if reset && q.journal != nil && (l != nil || !q.full(l)) {
		journal := q.journal(scope)
		if in.incognito {
			id, err := journal.SaveIncognitoReset(ctx, in.id, []byte(in.pendingNative))
			if err != nil {
				if q.resetStoreFailed == nil {
					q.resetStoreFailed = make(map[feishuScope]bool)
				}
				q.resetStoreFailed[scope] = true
				event = q.messageEvent(scope, in.id, "admission", "rejected", zap.String("reason", "incognito_reset_not_saved"))
				return errors.Join(errIncognitoResetNotSaved, err)
			}
			if id == 0 {
				return nil
			}
			in.pendingID, in.pendingNative = id, ""
		} else if err := journal.Clear(ctx); err != nil {
			if q.resetStoreFailed[scope] {
				return errors.Join(errIncognitoResetNotSaved, err)
			}
			return err
		}
		delete(q.resetStoreFailed, scope)
	}
	if q.resetStoreFailed[scope] {
		event = q.messageEvent(scope, in.id, "admission", "rejected", zap.String("reason", "incognito_reset_not_saved"))
		return errIncognitoResetNotSaved
	}
	if reset && l != nil {
		l.generation++
		if l.cancelTurn != nil {
			l.cancelTurn()
		}
		q.pending -= l.waitCount()
		for _, queued := range l.waiting {
			if id := queued.message.id; id != "" && queued.message.questionClick == nil {
				q.complete(admissionKey{scope: scope, id: id})
			}
		}
		clear(l.waiting)
		l.waiting = l.waiting[:0]
		for _, wake := range l.wakes {
			if wake.work.shell != nil {
				l.shell = nil
			}
			if wake.work.timer != nil {
				l.timer = nil
			}
		}
		l.wakes = nil
	} else if q.full(l) {
		event = q.messageEvent(scope, in.id, "admission", "rejected", zap.String("reason", "queue_full"))
		return errBusy
	}
	if reset {
		q.stopDownloads(scope)
	}
	if in.pendingNative != "" && q.journal != nil {
		id, err := q.journal(scope).Save(ctx, in.id, []byte(in.pendingNative))
		if err != nil {
			return err
		}
		if id == 0 {
			return nil
		}
		in.pendingID = id
		in.pendingNative = ""
	}
	q.questions.noteInput(scope, in)
	q.seen[key] = struct{}{} // Keep every queued or running ID pinned.
	q.enqueue(scope, laneWork{message: in})
	event = q.messageEvent(scope, in.id, "admission", "enqueued")
	return nil
}

// runControls preserves ordering between a menu and its callbacks, independent
// of the model lane. Admission and worker retirement use the same lock.
func (q *inbox) runControls(scope feishuScope) {
	for {
		q.mu.Lock()
		pending := q.controls[scope]
		if len(pending) == 0 {
			delete(q.controls, scope)
			q.mu.Unlock()
			return
		}
		in := pending[0]
		pending[0] = incoming{}
		q.controls[scope] = pending[1:]
		q.mu.Unlock()
		if q.ctx.Err() == nil {
			q.control(q.ctx, in)
		}
		q.mu.Lock()
		q.complete(admissionKey{scope: scope, id: in.id})
		q.mu.Unlock()
	}
}

func (q *inbox) tryAdmitTimer(ctx context.Context, wake tickerWake) bool {
	if !q.mu.TryLock() {
		return false
	}
	defer q.mu.Unlock()
	if q.handleTimer == nil || q.intake.Err() != nil || q.ctx.Err() != nil || ctx.Err() != nil ||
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
	if q.handleShell == nil || q.intake.Err() != nil || q.ctx.Err() != nil || ctx.Err() != nil ||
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

func (q *inbox) tryAdmitRestart(ctx context.Context, scope feishuScope) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.intake.Err() != nil || q.ctx.Err() != nil || ctx.Err() != nil || !q.restartBot.authorizes(scope) {
		return true
	}
	if q.full(q.lanes[scope]) {
		return false
	}
	q.enqueue(scope, laneWork{restart: true})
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
	if q.fetchFile != nil && work.message.asyncFile() {
		work.message.download = q.startFiles(scope, work.message)
	}
	l := q.lanes[scope]
	if l != nil {
		work.generation = l.generation
		if work.shell != nil || work.timer != nil || work.restart {
			l.wakes = append(l.wakes, scheduledWake{work, len(l.waiting)})
			if work.shell != nil {
				l.shell = work.shell
			}
			if work.timer != nil {
				l.timer = work.timer
				select {
				case l.arrived <- struct{}{}:
				default:
				}
			}
			return
		}
		l.waiting = append(l.waiting, work)
		firstAfterSelectionEdits := q.questions != nil && len(l.waiting) > 1 &&
			l.leadingSelectionEdits() == len(l.waiting)-1
		if work.message.command != "" || firstAfterSelectionEdits || len(l.waiting) == 1 &&
			(work.message.questionClick != nil || work.followsUp(true) || work.message.pendingFileCheck()) {
			select {
			case l.arrived <- struct{}{}:
			default:
			}
		}
		return
	}
	l = &lane{held: true, debug: q.recent[scope], arrived: make(chan struct{}, 1), timer: work.timer, shell: work.shell}
	delete(q.recent, scope)
	if l.debug.tracker == nil {
		l.debug.tracker = new(busyturn.Tracker[string])
	}
	q.lanes[scope] = l
	q.workers.Add(1)
	go q.run(scope, l, work)
}

// Fold a leading compression command into the first ordinary message already
// present. Pinned IDs and pending capacity are retired exactly once, including
// coalesced compression markers that do not appear in a model request.
func (q *inbox) foldCompact(scope feishuScope, l *lane, work laneWork) (laneWork, *[]incoming) {
	var tail []incoming
	folded := false
	for len(l.waiting) > 0 {
		head := l.waiting[0]
		in := head.message
		if in.command != chatcommands.Compact && (!head.followsUp(true) || in.questionClick != nil || q.questions != nil && q.questions.separateText(scope, in)) {
			break
		}
		in = l.pop().message
		q.pending--
		if in.command == chatcommands.Compact {
			l.consumed = append(l.consumed, in.id)
			continue
		}
		if !folded {
			l.consumed = append(l.consumed, work.message.id)
			work.message = in
			folded = true
		} else {
			l.consumed = append(l.consumed, in.id)
			tail = append(tail, in)
		}
	}
	if !folded {
		return work, nil
	}
	return work, &tail
}

func (q *inbox) run(scope feishuScope, l *lane, work laneWork) {
	defer q.workers.Done()
	first := true
	for {
		q.mu.Lock()
		ctx, cancel := context.WithCancel(q.ctx)
		if work.generation != l.generation {
			cancel()
		}
		l.cancelTurn = cancel
		downloads := q.filesFor(scope)
		var compactBatch *[]incoming
		if ctx.Err() == nil && work.message.command == chatcommands.Compact {
			work, compactBatch = q.foldCompact(scope, l, work)
		}
		work.message = work.message.freezeFile()
		l.held = false
		if first {
			l.noteDequeued(work.message)
			first = false
		}
		l.debug.tracker.Handoff(time.Now())
		q.mu.Unlock()
		var recovery *conversation.Recovery
		if q.restartBot != nil {
			recovery = q.restartBot.storage.RestartRecovery(feishuIdentity(scope), q.restartBot.authorizeIdentity)
		}
		state := &laneRecovery{handoff: recovery}
		if q.observeStop != nil {
			q.observeStop()
		}
		handled := q.intake.Err() == nil && ctx.Err() == nil
		if handled {
			turn := queuedTurnContext{compactBatch: compactBatch, downloads: downloads, Context: ctx, inbox: q, lane: l, scope: scope, recovery: state}
			if work.restart {
				b := *q.restartBot
				recovery.Resume(turn, b.logger, func(ctx context.Context) bool {
					return turn.owns(ctx, scope) && b.authorizeIdentity(ctx, feishuIdentity(scope)) == nil
				}, func(ctx context.Context, previous conversation.RecoveryProgress) (conversation.RecoveryProgress, error) {
					progress, err := b.restartNotice(ctx, scope, previous)
					if err == nil {
						state.progress = progress
					}
					return progress, err
				}, func(ctx context.Context) {
					b.serveTurn(ctx, incoming{}, &scope)
				})
			} else if work.timer != nil {
				if turn.owns(ctx, scope) && allowsScope(q.cfg, scope) {
					q.handleTimer(turn, *work.timer)
				}
			} else if work.shell != nil {
				q.handleShell(turn, *work.shell)
			} else {
				in := work.message
				if q.questions == nil || in.command != "" ||
					q.questions.route(turn, scope, &in) {
					q.messageEvent(scope, in.id, "dispatch", "handler_started").write(q.ctx)
					q.handle(turn, in)
				} else {
					q.messageEvent(scope, in.id, "dispatch", "routed_without_handler").write(q.ctx)
				}
			}
		} else {
			q.messageEvent(scope, work.message.id, "dispatch", "skipped", zap.String("reason", "intake_or_worker_stopped")).write(q.ctx)
		}
		cancel()
		q.mu.Lock()
		l.cancelTurn = nil
		var interruptedRowID int64
		if state.interrupted {
			// A second restart belongs to the same original task, not to the
			// synthetic restart input just recorded by the resumed turn.
			if work.restart && recovery != nil {
				interruptedRowID = recovery.ClaimedTurnRowID()
			} else if snapshot := l.debug.tracker.Read(); snapshot.Turn.LogID == state.turnID {
				interruptedRowID = snapshot.Turn.RowID
			}
		}
		l.debug.tracker.Finish()
		q.pending--
		if work.timer != nil {
			l.timer = nil
		} else if work.shell != nil {
			l.shell = nil
		} else if !work.restart && work.message.questionClick == nil {
			q.complete(admissionKey{scope: scope, id: work.message.id})
		}
		for _, id := range l.consumed {
			q.complete(admissionKey{scope: scope, id: id})
		}
		clear(l.consumed)
		l.consumed = l.consumed[:0]
		if q.observeStop != nil {
			q.observeStop()
		}
		if conversation.IsShutdown(q.ctx) && recovery != nil {
			dropped := state.dropped
			if !handled && work.message.id != "" {
				dropped = appendFeishuDropped(dropped, work.message)
			}
			var skipped []queuedMessageEvent
			for _, next := range l.waiting {
				if next.message.id != "" {
					dropped = appendFeishuDropped(dropped, next.message)
					delete(q.seen, admissionKey{scope: scope, id: next.message.id})
					skipped = append(skipped, q.messageEvent(scope, next.message.id, "dispatch", "skipped", zap.String("reason", "service_shutdown_while_queued")))
				}
			}
			q.pending -= l.waitCount()
			q.mu.Unlock()
			// Keep ownership while persisting and publishing the stopped lane.
			recovery.Interrupted = state.interrupted
			recovery.InterruptedTurnID = state.turnID
			recovery.InterruptedTurnRowID = interruptedRowID
			q.restartBot.stopLane(q.ctx, scope, recovery, state.progress, dropped)
			q.mu.Lock()
			delete(q.lanes, scope)
			q.mu.Unlock()
			for _, event := range skipped {
				event.write(q.ctx)
			}
			return
		}
		if recovery != nil {
			select {
			case q.capacity <- struct{}{}:
			default:
			}
		}
		switch {
		case len(l.wakes) > 0 && l.wakes[0].ahead == 0:
			work = l.wakes[0].work
			l.wakes[0] = scheduledWake{}
			l.wakes = l.wakes[1:]
		case len(l.waiting) > 0:
			work = l.pop()
		default:
			q.rememberDebug(scope, l.debug)
			delete(q.lanes, scope)
			q.mu.Unlock()
			return
		}
		l.held = true
		q.mu.Unlock()
	}
}

// waitCount, pop and complete run with the admission lock held.
func (l *lane) waitCount() int {
	return len(l.waiting) + len(l.wakes)
}

func (l *lane) pop() laneWork {
	for i := range l.wakes {
		if l.wakes[i].ahead > 0 {
			l.wakes[i].ahead--
		}
	}
	work := l.waiting[0]
	work.message = work.message.freezeFile()
	l.noteDequeued(work.message)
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
	for scope := range q.downloads {
		q.stopDownloads(scope)
	}
	q.mu.Unlock()
	q.workers.Wait()
}
