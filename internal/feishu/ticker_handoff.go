package feishu

import (
	"context"
	"fmt"

	"flashclaw/internal/storage/sqlite"
)

// bindTickerWake revalidates the exact persisted mapping before opening a turn.
// A nil store and nil error mean there is no pending work.
func (h *History) bindTickerWake(ctx context.Context, wake tickerWake) (*sqlite.ScopedFeishuTickers, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, scope := wake.mapping.Key, wake.mapping.Scope
	// ClaimTurnInputs also calls this in-memory authorizer inside its write transaction.
	timers, err := h.writer.BindFeishuTickers(ctx, key, scope, h.authorize)
	if err != nil {
		return nil, fmt.Errorf("bind Feishu timer wake: %w", err)
	}
	pending, err := timers.HasPendingTickerEvents(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("inspect Feishu timer wake: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !pending {
		return nil, nil
	}
	return timers, nil
}
