package feishu

import (
	"context"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite"
)

const (
	tickerCandidatePage = 8
	tickerFireBatch     = 8
	tickerPollInterval  = time.Second
	tickerPollTimeout   = time.Second
)

// tickerWake identifies the existing lane and storage partition for pending
// timer work. A wake carries no event payload or user message.
type tickerWake struct {
	mapping sqlite.FeishuMapping
}

// tryTickerWake must return immediately, including when a lane is busy or
// unavailable. True means the lane accepted or coalesced the wake. Events stay
// pending regardless of the result, so the receiver must tolerate repeats.
type tryTickerWake func(context.Context, tickerWake) bool

// tickerDispatcher polls one app/operator using its current scope authorizer.
// The caller owns the store and runs one dispatcher for this actor.
type tickerDispatcher struct {
	store          *sqlite.Store
	app, operator  string
	authorizeScope func(context.Context, sqlite.FeishuScope) bool
	tryWake        tryTickerWake
	now            func() time.Time
	logger         *zap.Logger
}

func (d tickerDispatcher) authorize(ctx context.Context, scope sqlite.FeishuScope) bool {
	return ctx.Err() == nil && scope.AppID == d.app && scope.UserOpenID == d.operator &&
		d.authorizeScope(ctx, scope)
}

// run owns the poll clock and returns on cancellation with no background work.
func (d tickerDispatcher) run(ctx context.Context) {
	startedAt := d.now()
	clock := time.NewTicker(tickerPollInterval)
	defer clock.Stop()
	var cursor int64
	for ctx.Err() == nil {
		cursor = d.poll(ctx, startedAt, cursor)
		select {
		case <-ctx.Done():
			return
		case <-clock.C:
		}
	}
}

// poll processes one page per iteration, including pages with no candidates.
func (d tickerDispatcher) poll(ctx context.Context, startedAt time.Time, cursor int64) int64 {
	if ctx.Err() != nil {
		return cursor
	}
	now := d.now()
	discovery, cancel := context.WithTimeout(ctx, tickerPollTimeout)
	page, next, err := d.store.ListFeishuTickerCandidates(discovery, d.app, d.operator, cursor, tickerCandidatePage, now, d.authorize)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			d.logger.Warn("Feishu timer candidate discovery failed")
		}
		return cursor
	}
	for _, mapping := range page {
		if ctx.Err() != nil {
			break
		}
		work, cancel := context.WithTimeout(ctx, tickerPollTimeout)
		d.dispatch(work, mapping, startedAt, now)
		cancel()
	}
	return next
}

func (d tickerDispatcher) dispatch(ctx context.Context, mapping sqlite.FeishuMapping, startedAt, now time.Time) {
	// Binding checks current authorization and the exact stored mapping.
	timers, err := d.store.BindFeishuTickers(ctx, mapping.Key, mapping.Scope, d.authorize)
	if err != nil {
		d.logger.Debug("Feishu timer scope unavailable")
		return
	}
	// Replay recovery lazily against the same cutoff. Once missed deadlines
	// are advanced, later passes leave them alone. This also covers scopes
	// that become authorized after startup without retaining a scope cache.
	pending, err := timers.ResumeTickers(ctx, startedAt)
	if err != nil {
		d.logger.Warn("Feishu timer recovery failed")
		return
	}
	fired, err := timers.FireTickers(ctx, now, tickerFireBatch)
	if err != nil && ctx.Err() == nil {
		d.logger.Warn("Feishu timer firing failed")
	}
	if (pending || fired > 0) && d.authorize(ctx, mapping.Scope) && ctx.Err() == nil {
		d.tryWake(ctx, tickerWake{mapping: mapping})
	}
}
