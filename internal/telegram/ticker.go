package telegram

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/timers"
	"flashclaw/internal/turnprogress"
)

const tickerBatchSize = timers.BatchSize

type tickerTopicKey struct{}

type topicTickerStore interface {
	conversation.TickerCommandStore
	HasPendingTickerEvents(context.Context, conversation.Key) (bool, error)
	AnnounceTickerEvents(context.Context, conversation.Key, int) ([]conversation.TickerEvent, error)
	ClaimTickerInputs(context.Context, conversation.Key, int64, int, func(int64, []conversation.TickerEvent)) (string, error)
	PrepareTickerTurn(func(int64, []conversation.TickerEvent)) conversation.PrepareTickerBatch
}

type topicTickers struct {
	store        topicTickerStore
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
	event   conversation.TickerEvent
	display atomic.Pointer[progressMessage]
}

func withTopicTickers(ctx context.Context, store topicTickerStore, key conversation.Key, now func() time.Time) context.Context {
	return context.WithValue(ctx, tickerTopicKey{}, newTopicTickers(store, key, now))
}

func newTopicTickers(store topicTickerStore, key conversation.Key, now func() time.Time) *topicTickers {
	return &topicTickers{store: store, key: key, now: now, wake: make(chan struct{}, 1), progressWake: make(chan struct{}, 1),
		announced: make(map[int64]*tickerNotice)}
}

func tickersIn(ctx context.Context) *topicTickers {
	t, _ := ctx.Value(tickerTopicKey{}).(*topicTickers)
	return t
}

func (t *topicTickers) manage(ctx context.Context, cmd conversation.TickerCommand) (conversation.TickerResult, error) {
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
	events, err := t.store.AnnounceTickerEvents(ctx, t.key, min(remaining, tickerBatchSize))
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

func (t *topicTickers) reportClaim(events []conversation.TickerEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, event := range events {
		notice := t.announced[event.ID]
		delete(t.announced, event.ID)
		if notice == nil {
			notice = &tickerNotice{event: event}
		}
		t.reportEvent(notice, event.Announced)
	}
}

func (t *topicTickers) next(ctx context.Context) (*tickerNotice, error) {
	pending, err := t.hasPending(ctx)
	if err != nil || !pending {
		return nil, err
	}
	return &tickerNotice{}, nil
}

func (t *topicTickers) hasPending(ctx context.Context) (bool, error) {
	return t.store.HasPendingTickerEvents(ctx, t.key)
}

func (t *topicTickers) reportEvent(notice *tickerNotice, resume bool) {
	if t.report != nil {
		(*t.report)(progressLine{text: turnprogress.TickerTriggerLine(notice.event, resume), ticker: notice, resume: resume})
	}
}

func (t *topicTickers) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	clear(t.announced)
	t.display.mu.Lock()
	t.display.latest = nil
	t.display.mu.Unlock()
}
