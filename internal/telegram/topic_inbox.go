package telegram

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/storage/sqlite"
)

// The polling handler enqueues updates. Only the topic worker removes them.
type topicInbox struct {
	downloads        *inboundfiles.Scope
	fetch            func(context.Context, incoming) (string, error)
	downloadLifetime context.Context
	retiredDownloads sync.WaitGroup
	journal          *sqlite.PendingInbox
	lifetime         context.Context
	arrival          uint64
	generation       uint64
	cancelTurn       context.CancelFunc
	mu               sync.Mutex
	items            []incoming
	albums           map[string]*photoAlbum
	recentAlbums     map[string][]int
	albumRing        [albumRecentSize]string
	albumNext        int
	// A coalesced admission signal for the worker or its active wait.
	arrived  chan struct{}
	controls chan incoming

	// The worker holds the first item that needs separate handling here.
	pending          incoming
	debug            topicDebug
	resetStoreFailed bool
}

func newTopicInbox() *topicInbox {
	q := &topicInbox{
		items: make([]incoming, 0, topicQueue), arrived: make(chan struct{}, 1), controls: make(chan incoming, topicQueue),
	}
	q.debugPhase(debugIdle)
	return q
}

func (q *topicInbox) enqueue(item incoming) bool {
	admission := q.admit(item, time.Now())
	return admission == inboxAccepted || admission == inboxDuplicate
}

func (q *topicInbox) admit(item incoming, now time.Time) inboxAdmission {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lifetime != nil && q.lifetime.Err() != nil {
		return inboxStopped
	}
	if item.command == commandNew && !item.recovered {
		if q.journal != nil {
			if item.incognito {
				id, err := q.journal.SaveIncognitoReset(q.lifetime, strconv.Itoa(item.messageID), []byte(item.pendingNative))
				if err != nil {
					q.resetStoreFailed = true
					return inboxIncognitoResetNotSaved
				}
				if id == 0 {
					return inboxDuplicate
				}
				item.pendingID, item.pendingNative = id, ""
			} else if q.journal.Clear(q.lifetime) != nil {
				if q.resetStoreFailed {
					return inboxIncognitoResetNotSaved
				}
				return inboxStoreFailed
			}
		}
		q.resetStoreFailed = false
		// Cut the generation at admission, even if the old inbox was full.
		q.generation++
		q.resetDownloads()
		if q.cancelTurn != nil {
			q.cancelTurn()
		}
		q.pending = incoming{}
		clear(q.items)
		q.items = q.items[:0]
		q.albums = nil
		q.recentAlbums = nil
	}
	if q.resetStoreFailed && !item.command.OutOfBand() {
		return inboxIncognitoResetNotSaved
	}
	item.generation = q.generation
	if item.command.OutOfBand() {
		select {
		case q.controls <- item:
			return inboxAccepted
		default:
			return inboxFull
		}
	}
	if q.lifetime != nil && item.isUserInput() {
		q.arrival++
		item.arrival = q.arrival
	}
	if item.albumGroup != "" {
		admission, reservation := q.addAlbumMember(item)
		if admission != inboxAccepted {
			return admission
		}
		item = reservation
	} else if item.pendingID == 0 && len(q.items) >= topicQueue {
		return inboxFull
	}
	if state := q.journalItem(&item); state != inboxAccepted {
		return state
	}
	if item != (incoming{}) {
		q.startDownload(&item)
		q.items = append(q.items, item)
	}
	select {
	case q.arrived <- struct{}{}:
	default:
	}
	return inboxAccepted
}

// Journal each native member before publishing it. An album reservation is
// not a second input and never owns the other members' receipts.
func (q *topicInbox) journalItem(item *incoming) inboxAdmission {
	if item.pendingNative != "" && q.journal != nil {
		id, err := q.journal.Save(q.lifetime, strconv.Itoa(item.messageID), []byte(item.pendingNative))
		if err != nil {
			return inboxStoreFailed
		}
		if id == 0 {
			return inboxDuplicate
		}
		item.pendingID = id
		item.pendingNative = ""
	}
	return inboxAccepted
}

// beginWork pairs selection with reset admission. A selected but not yet
// started item from the previous generation cannot dispatch after a reset.
func (q *topicInbox) beginWork(parent context.Context, generation uint64) (context.Context, func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	if generation != q.generation {
		cancel()
	}
	q.cancelTurn = cancel
	return ctx, func() {
		cancel()
		q.mu.Lock()
		q.cancelTurn = nil
		q.mu.Unlock()
	}
}

func (q *topicInbox) epoch() uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.generation
}

func (q *topicInbox) pop() incoming { return q.popAt(time.Now()) }

func (q *topicInbox) popAt(now time.Time) incoming {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.popHead(now)
}

func (q *topicInbox) popHead(now time.Time) incoming {
	if len(q.items) == 0 {
		return incoming{}
	}
	item := q.items[0]
	if album := item.album; album != nil {
		delete(q.albums, album.group)
		ids := make([]int, len(album.members))
		for i, member := range album.members {
			ids[i] = member.messageID
		}
		q.rememberAlbum(album.group, ids)
		sortAlbumMembers(album)
		item.messageID = album.members[len(album.members)-1].messageID
	}
	q.removeHead()
	return item.freezeFile()
}

func (q *topicInbox) removeHead() {
	last := copy(q.items, q.items[1:])
	q.items[last] = incoming{}
	q.items = q.items[:last]
}

// Hold the candidate while checking automatic events. It remains pending
// until it is actually handed to the processing path.
func (q *topicInbox) holdNext() incoming {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == (incoming{}) {
		q.pending = q.popHead(time.Now())
	}
	return q.pending
}

func (q *topicInbox) handoff(item incoming) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if item == q.pending {
		q.pending = incoming{}
	}
	now := time.Now()
	q.noteDequeued(item, now)
	q.debug.Handoff(now)
}

// noteDequeued is called with q.mu held.
func (q *topicInbox) noteDequeued(item incoming, now time.Time) {
	if item.messageID > 0 && item.callback == nil && item.menuClick == nil {
		q.debug.lastMessage = debugMessage{id: item.messageID, at: now}
	}
}

func (q *topicInbox) next() incoming {
	item := q.holdNext()
	if item != (incoming{}) {
		q.handoff(item)
	}
	return item
}

func (q *topicInbox) nextIsReset() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending != (incoming{}) {
		return q.pending.command == commandNew
	}
	return len(q.items) != 0 && q.items[0].command == commandNew
}

// followUpHead is called with q.mu held. Pending precedes the inbox when
// an automatic turn won the worker's handoff.
func (q *topicInbox) followUpHead() incoming {
	if q.pending != (incoming{}) {
		return q.pending
	}
	if len(q.items) != 0 {
		return q.items[0]
	}
	return incoming{}
}

// Drain only the messages already available at this checkpoint. Messages
// arriving after the snapshot cannot extend the batch.
func (q *topicInbox) drainFollowUps(active *pendingQuestion) (items []incoming) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.drainLocked(active)
}

func (q *topicInbox) drainCurrent(generation uint64, active *pendingQuestion) []incoming {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.generation != generation {
		return nil
	}
	return q.drainLocked(active)
}

// A leading /compact and the ordinary inputs already behind it belong to one
// request. Freeze the suffix before any compaction, receipt or provider I/O.
func (q *topicInbox) foldCompact(item incoming, active *pendingQuestion) incoming {
	if item.command != commandCompact {
		return item
	}
	batch := q.drainCurrent(item.generation, active)
	for i, in := range batch {
		if in.command == "" {
			tail := batch[i+1:]
			in.compactBatch = &tail
			return in
		}
	}
	return item
}

func (q *topicInbox) drainLocked(active *pendingQuestion) (items []incoming) {
	if q.lifetime != nil && q.lifetime.Err() != nil {
		return nil
	}
	for {
		item := q.followUpHead()
		if item.command != commandCompact && item.blocksFollowUps(active) {
			break
		}
		now := time.Now()
		if q.pending != (incoming{}) {
			q.pending = incoming{}
		} else {
			item = q.popHead(now)
		}
		q.noteDequeued(item, now)
		items = append(items, item)
	}
	return
}

func nextTopicItem(ctx context.Context, queue *topicInbox, preferUser, preferShell bool, logger *zap.Logger) (incoming, bool) {
	tickers, completions := tickersIn(ctx), shellCompletionsIn(ctx)
	var tickerWake, shellWake <-chan struct{}
	if tickers != nil {
		tickerWake = tickers.wake
	}
	if completions != nil {
		shellWake = completions.wake
	}
	tickerReady, shellReady := false, false
	defer func() {
		// Preserve a consumed wake when a command or another event wins.
		if tickerReady {
			tickers.signal()
		}
		if shellReady {
			completions.signal()
		}
	}()
	for ctx.Err() == nil {
		generation := queue.epoch()
		item := queue.holdNext()
		if ctx.Err() != nil {
			return incoming{}, false
		}
		if item.command != "" || preferUser && item != (incoming{}) {
			queue.handoff(item)
			return item, true
		}
		select {
		case <-tickerWake:
			tickerReady = true
		default:
		}
		shellWait := shellWake
		if completions != nil && !completions.retryAt.IsZero() {
			shellReady = !time.Now().Before(completions.retryAt)
			if !shellReady {
				// Keep ordinary signals coalesced while a retry is cooling down.
				shellWait = nil
			}
		}
		select {
		case <-shellWait:
			shellReady = true
		default:
		}
		for _, shell := range [2]bool{preferShell, !preferShell} {
			if ctx.Err() != nil {
				return incoming{}, false
			}
			var event incoming
			switch {
			case shell && shellReady:
				shellReady = false
				queue.debugPhase(debugStore)
				event.completion = completions.takeNext(ctx, logger)
				if !completions.retryAt.IsZero() {
					shellWait = nil
				}
			case !shell && tickerReady:
				tickerReady = false
				queue.debugPhase(debugStore)
				notice, err := tickers.next(ctx)
				if err != nil && ctx.Err() == nil {
					logger.Warn("session timer claim failed", zap.Error(err))
				}
				event.ticker = notice
			}
			if event != (incoming{}) {
				event.generation = generation
				queue.handoff(event)
				return event, true
			}
		}
		if item != (incoming{}) {
			queue.handoff(item)
			return item, true
		}
		queue.debugPhase(debugIdle)
		var timer *time.Timer
		var retry <-chan time.Time
		if completions != nil && !completions.retryAt.IsZero() {
			timer = time.NewTimer(time.Until(completions.retryAt))
			retry = timer.C
		}
		select {
		case <-ctx.Done():
		case <-queue.arrived:
		case <-tickerWake:
			tickerReady = true
		case <-shellWait:
			shellReady = true
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
		}
	}
	return incoming{}, false
}

// discardStopped runs only on the topic worker. Album reservations can span
// other queued messages, so restore arrival order before rendering previews.
func (q *topicInbox) discardStopped(selected incoming) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	type dropped struct {
		arrival uint64
		preview string
	}
	var previews []dropped
	add := func(item incoming) {
		if !item.isUserInput() || item.pendingID != 0 {
			return // Durable native inputs resume from the journal.
		}
		preview := item.dropPreview
		if preview == "" {
			preview = previewInput(item.text, "", item)
		}
		previews = append(previews, dropped{item.arrival, preview})
	}
	addItem := func(item incoming) {
		if item.album == nil {
			add(item)
			return
		}
		for _, member := range item.album.members {
			add(member)
		}
	}
	addItem(selected)
	addItem(q.pending)
	for _, item := range q.items {
		addItem(item)
	}
	q.pending = incoming{}
	clear(q.items)
	q.items = nil
	q.albums = nil
	slices.SortStableFunc(previews, func(a, b dropped) int { return cmp.Compare(a.arrival, b.arrival) })
	lines := make([]string, 0, len(previews))
	for _, item := range previews {
		lines = append(lines, conversation.DroppedInputLine(item.preview))
	}
	return lines
}
