package feishu

import (
	"context"
	"time"

	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
)

const tickerCandidatePage = 8

// tickerWake identifies the existing lane and storage partition for pending
// timer work. A wake carries no event payload or user message.
type tickerWake struct {
	mapping sqlite.FeishuMapping
}

// tryTickerWake must return immediately, including when a lane is busy or
// unavailable. True means the lane accepted or coalesced the wake. Events stay
// pending regardless of the result, so the receiver must tolerate repeats.
type tryTickerWake func(context.Context, tickerWake) bool

// tickerSource is ready to register with the service scheduler once the
// Feishu lane can consume timer wakes.
func (h *History) tickerSource(tryWake tryTickerWake) timers.Source {
	return timers.Source{
		Discover: func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
			page, next, err := h.writer.ListFeishuTickerCandidates(ctx, h.cfg.AppID, h.cfg.UserOpenID, cursor, tickerCandidatePage, now, h.authorize)
			if err != nil {
				return nil, cursor, err
			}
			targets := make([]timers.Target, 0, len(page))
			for _, mapping := range page {
				targets = append(targets, h.tickerTarget(mapping, tryWake))
			}
			return targets, next, nil
		},
	}
}

func (h *History) tickerTarget(mapping sqlite.FeishuMapping, tryWake tryTickerWake) timers.Target {
	key, scope := mapping.Key, mapping.Scope
	lanes := func(pending bool, err error) ([]int, error) {
		if err != nil || !pending {
			return nil, err
		}
		return []int{key.ThreadID}, nil
	}
	return timers.Target{
		ID: int64(key.ThreadID),
		Open: func(ctx context.Context) (timers.Operations, error) {
			store, err := h.writer.BindFeishuTickers(ctx, key, scope, h.authorize)
			if err != nil {
				return timers.Operations{}, err
			}
			return timers.Operations{
				Recover: func(ctx context.Context, at time.Time) ([]int, error) {
					return lanes(store.ResumeTickers(ctx, at))
				},
				Fire: store.FireTickers,
				Pending: func(ctx context.Context) ([]int, error) {
					return lanes(store.HasPendingTickerEvents(ctx, key))
				},
			}, nil
		},
		Wake: func(ctx context.Context, _ int) {
			if h.authorize(ctx, scope) {
				tryWake(ctx, tickerWake{mapping: mapping})
			}
		},
	}
}
