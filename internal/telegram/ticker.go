package telegram

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/timers"
	"flashclaw/internal/turnprogress"
)

const tickerBatchSize = timers.BatchSize

type tickerTopicKey struct{}

type topicTickers struct {
	store        conversation.TickerStore
	scoped       *single.TextHistory
	key          conversation.Key
	now          func() time.Time
	wake         chan struct{}
	progressWake chan struct{}

	mu        sync.Mutex
	report    *func(progressLine)
	announced map[int64]*tickerNotice
	display   topicDisplay
}

type tickerNotice struct {
	event    conversation.TickerEvent
	deferred bool
	display  atomic.Pointer[progressMessage]
}

func withTopicTickers(ctx context.Context, store conversation.TickerStore, key conversation.Key, now func() time.Time) context.Context {
	return context.WithValue(ctx, tickerTopicKey{}, newTopicTickers(store, key, now))
}

func newTopicTickers(store conversation.TickerStore, key conversation.Key, now func() time.Time) *topicTickers {
	return &topicTickers{store: store, key: key, now: now, wake: make(chan struct{}, 1), progressWake: make(chan struct{}, 1),
		announced: make(map[int64]*tickerNotice)}
}

func tickersIn(ctx context.Context) *topicTickers {
	t, _ := ctx.Value(tickerTopicKey{}).(*topicTickers)
	return t
}

func (t *topicTickers) manage(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
	if t.scoped != nil {
		return cmd.Execute(ctx, t.scoped, t.key, t.now())
	}
	return cmd.Execute(ctx, t.store, t.key, t.now())
}

func (t *topicTickers) setProgress(report func(progressLine)) func() {
	t.mu.Lock()
	t.report = &report
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.report == &report {
			t.report = nil
		}
	}
}

func (t *topicTickers) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

func (t *topicTickers) notify() {
	t.signal()
	select {
	case t.progressWake <- struct{}{}:
	default:
	}
}

func (t *topicTickers) announce(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	remaining := turnProgressQueueLines - len(t.announced)
	if t.report == nil || remaining <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var events []conversation.TickerEvent
	var err error
	if t.scoped != nil {
		events, err = t.scoped.AnnounceTickerEvents(ctx, t.key, min(remaining, tickerBatchSize))
	} else {
		events, err = t.store.AnnounceTickerEvents(ctx, t.key, min(remaining, tickerBatchSize))
	}
	if err != nil {
		return err
	}
	for _, event := range events {
		notice := &tickerNotice{event: event}
		t.announced[event.ID] = notice
		t.reportEvent(notice, false)
	}
	return nil
}

func (t *topicTickers) runAnnouncements(ctx context.Context, logger *zap.Logger) {
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-t.progressWake:
			if err := t.announce(ctx); err != nil && ctx.Err() == nil {
				logger.Warn("timer progress notification failed", zap.Error(err))
			}
		}
	}
}

func (t *topicTickers) take(ctx context.Context, limit int) ([]*tickerNotice, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	events, err := t.store.TakeTickerEvents(ctx, t.key, limit)
	if err != nil {
		return nil, err
	}
	notices := t.reportClaim(events)
	if len(events) == limit {
		t.signal() // The request budget may have left events for another turn.
	}
	return notices, nil
}

func (t *topicTickers) reportClaim(events []conversation.TickerEvent) []*tickerNotice {
	t.mu.Lock()
	defer t.mu.Unlock()
	notices := make([]*tickerNotice, 0, len(events))
	for _, event := range events {
		notice := t.announced[event.ID]
		delete(t.announced, event.ID)
		if notice == nil {
			notice = &tickerNotice{event: event}
		}
		t.reportEvent(notice, event.Announced)
		notices = append(notices, notice)
	}
	return notices
}

func (t *topicTickers) next(ctx context.Context) (*tickerNotice, error) {
	if t.scoped != nil {
		pending, err := t.hasPending(ctx)
		if err != nil || !pending {
			return nil, err
		}
		return &tickerNotice{deferred: true}, nil
	}
	notices, err := t.take(ctx, 1)
	if err != nil || len(notices) == 0 {
		return nil, err
	}
	return notices[0], nil
}

func (t *topicTickers) hasPending(ctx context.Context) (bool, error) {
	if t.scoped != nil {
		return t.scoped.HasPendingTickerEvents(ctx, t.key)
	}
	return t.store.HasPendingTickerEvents(ctx, t.key)
}

func (t *topicTickers) reportEvent(notice *tickerNotice, resume bool) {
	if t.report != nil {
		(*t.report)(progressLine{text: turnprogress.TickerTriggerLine(notice.event, resume), ticker: notice, resume: resume})
	}
}

func (t *topicTickers) start(notice *tickerNotice) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reportEvent(notice, notice.event.Announced)
}

func (t *topicTickers) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.announced)
	t.display.mu.Lock()
	t.display.latest = nil
	t.display.mu.Unlock()
}

func tickerTarget(store conversation.TickerStore, chatID int64, wake func(context.Context, conversation.Key)) timers.Target {
	return timers.Target{
		ID: chatID,
		Open: func(context.Context) (timers.Operations, error) {
			return timers.Operations{
				Recover: func(ctx context.Context, at time.Time) ([]int, error) {
					return store.ResumeTickers(ctx, chatID, at, maxTopics)
				},
				Fire: func(ctx context.Context, at time.Time, limit int) (int, error) {
					return store.FireTickers(ctx, chatID, at, limit)
				},
				Pending: func(ctx context.Context) ([]int, error) {
					return store.PendingTickerTopics(ctx, chatID, maxTopics)
				},
			}, nil
		},
		Wake: func(ctx context.Context, thread int) {
			wake(ctx, conversation.Key{ChatID: chatID, ThreadID: thread})
		},
	}
}

// TickerSource selects the configured chats and routes pending timer
// notifications to the owning topic through wake.
func TickerSource(store conversation.TickerStore, chatIDs []int64, wake func(context.Context, conversation.Key)) timers.Source {
	targets := make(map[int64]timers.Target, len(chatIDs))
	initial := make([]timers.Target, 0, len(chatIDs))
	for _, chatID := range chatIDs {
		target := tickerTarget(store, chatID, wake)
		targets[chatID] = target
		initial = append(initial, target)
	}
	return timers.Source{
		Initial: initial,
		Discover: func(ctx context.Context, now time.Time, _ int64) ([]timers.Target, int64, error) {
			active, err := store.ActiveTickerChats(ctx, chatIDs, now)
			if err != nil {
				return nil, 0, err
			}
			result := make([]timers.Target, 0, len(active))
			for _, chatID := range active {
				if target, ok := targets[chatID]; ok {
					result = append(result, target)
				}
			}
			return result, 0, nil
		},
	}
}
