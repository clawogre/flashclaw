package feishu

import (
	"context"
	"fmt"

	"flashclaw/internal/conversation"
)

// prepareTickerWake returns a request context for the wake's existing mapping.
// A nil context and nil error mean there is no pending work. The request
// lifecycle decides whether it has room to claim and record the events.
func (h *History) prepareTickerWake(ctx context.Context, wake tickerWake) (context.Context, error) {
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
	return conversation.WithRecordedFeishuTickerSource(ctx, timers.ClaimTurnInputs), nil
}
