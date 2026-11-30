package telegram

import (
	"context"
	"slices"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func (q *topicInbox) waitInput(allowFollowUp bool, active *pendingQuestion) tools.WaitReason {
	q.mu.Lock()
	defer q.mu.Unlock()
	if allowFollowUp && q.pending == (incoming{}) && len(q.items) != 0 && !q.items[0].blocksFollowUps(active) {
		return tools.WaitFollowUp
	}
	// A command can release the wait even if earlier items need separate turns.
	if q.pending.command != "" || slices.ContainsFunc(q.items, func(item incoming) bool { return item.command != "" }) {
		return tools.WaitCommand
	}
	return ""
}

func (q *topicInbox) waitFor(ctx context.Context, tickers *topicTickers, allowFollowUp bool, active *pendingQuestion, logger *zap.Logger) tools.WaitReason {
	var tickerWake <-chan struct{}
	if tickers != nil {
		tickerWake = tickers.wake
	}
	for checkTickers := tickers != nil; ctx.Err() == nil; {
		if reason := q.waitInput(allowFollowUp, active); reason != "" {
			return reason
		}
		if checkTickers {
			checkTickers = false
			// A signal may outlive the event it referred to. Check for a
			// durable pending event and leave the claim to the normal path.
			pending, err := tickers.store.HasPendingTickerEvents(ctx, tickers.key)
			if err == nil && pending {
				tickers.signal() // Keep the worker's notification if the event stays queued.
				return tools.WaitTicker
			}
			if err != nil && ctx.Err() == nil {
				logger.Warn("check pending timer events while waiting failed", zap.Error(err))
			}
		}
		select {
		case <-ctx.Done():
		case <-q.arrived:
		case <-tickerWake:
			checkTickers = true
		}
	}
	return ""
}
