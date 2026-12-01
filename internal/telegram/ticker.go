package telegram

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const tickerBatchSize = 64

type tickerTopicKey struct{}

type topicTickers struct {
	store        conversation.TickerStore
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

func withTopicTickers(ctx context.Context, store conversation.TickerStore, key conversation.Key, now func() time.Time) context.Context {
	return context.WithValue(ctx, tickerTopicKey{}, &topicTickers{
		store: store, key: key, now: now, wake: make(chan struct{}, 1), progressWake: make(chan struct{}, 1),
		announced: make(map[int64]*tickerNotice),
	})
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

func (t *topicTickers) take(ctx context.Context, limit int) ([]*tickerNotice, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	events, err := t.store.TakeTickerEvents(ctx, t.key, limit)
	if err != nil {
		return nil, err
	}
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
	if len(events) == limit {
		t.signal() // The request budget may have left events for another turn.
	}
	return notices, nil
}

func (t *topicTickers) reportEvent(notice *tickerNotice, resume bool) {
	if t.report != nil {
		status := " 触发"
		if resume {
			status = " 正在处理"
		}
		(*t.report)(progressLine{text: "⏱️ 定时器 " + notice.event.Name + status, ticker: notice, resume: resume})
	}
}

func (t *topicTickers) start(notice *tickerNotice) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reportEvent(notice, notice.event.Announced)
}

func (t *topicTickers) complete(notices []*tickerNotice) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.report != nil {
		for _, notice := range notices {
			(*t.report)(progressLine{text: "定时器 " + notice.event.Name + "：已处理，无需进一步操作", ticker: notice})
		}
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

func pollTickers(ctx context.Context, store conversation.TickerStore, chatID int64, now time.Time, topic func(int) *topicTickers) error {
	_, fireErr := store.FireTickers(ctx, chatID, now, tickerBatchSize)
	threads, err := store.PendingTickerTopics(ctx, chatID, maxTopics)
	if err != nil {
		return errors.Join(fireErr, err)
	}
	for _, thread := range threads {
		if t := topic(thread); t != nil {
			t.notify()
		}
	}
	return fireErr
}

func resumeTickers(ctx context.Context, store conversation.TickerStore, chatID int64, at time.Time, topic func(int) *topicTickers) error {
	startup, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	threads, err := store.ResumeTickers(startup, chatID, at, maxTopics)
	if err != nil {
		return fmt.Errorf("resume Telegram timers: %w", err)
	}
	for _, thread := range threads {
		topic(thread)
	}
	return nil
}

// Each chat keeps at most one queued wake. A busy or recovering chat does not
// hold up dispatch to other chats, and each still has its own firing batch.
func runTickerDispatch(ctx context.Context, store conversation.TickerStore, chatIDs []int64, wakes map[int64]chan struct{}, logger *zap.Logger) {
	clock := time.NewTicker(time.Second)
	defer clock.Stop()
	for ctx.Err() == nil {
		active, err := store.ActiveTickerChats(ctx, chatIDs, time.Now())
		if err != nil && ctx.Err() == nil {
			logger.Warn("discover active session timer chats failed", zap.Error(err))
		}
		for _, chatID := range active {
			select {
			case wakes[chatID] <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
		case <-clock.C:
		}
	}
}

func retryTickerRecovery(ctx context.Context, store conversation.TickerStore, chatID int64, resumeAt time.Time, topic func(int) *topicTickers, logger *zap.Logger) bool {
	clock := time.NewTicker(time.Second)
	defer clock.Stop()
	for ctx.Err() == nil {
		if err := resumeTickers(ctx, store, chatID, resumeAt, topic); err == nil {
			return true
		} else if ctx.Err() == nil {
			logger.Warn("session timer poll failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
		case <-clock.C:
		}
	}
	return false
}

func runTickerChat(ctx context.Context, store conversation.TickerStore, chatID int64, resumeAt time.Time, topic func(int) *topicTickers, wake <-chan struct{}, logger *zap.Logger) {
	if !resumeAt.IsZero() && !retryTickerRecovery(ctx, store, chatID, resumeAt, topic, logger) {
		return
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
		if ctx.Err() != nil {
			return
		}
		if err := pollTickers(ctx, store, chatID, time.Now(), topic); err != nil && ctx.Err() == nil {
			logger.Warn("session timer poll failed", zap.Error(err))
		}
	}
}
