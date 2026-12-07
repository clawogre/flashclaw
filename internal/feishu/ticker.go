package feishu

import (
	"context"
)

// tickerWake identifies the existing lane and storage partition for pending
// timer work. A wake carries no event payload or user message.
type tickerWake struct {
	mapping feishuMapping
}

// tryTickerWake must return immediately, including when a lane is busy or
// unavailable. True means the lane accepted or coalesced the wake. Events stay
// pending regardless of the result, so the receiver must tolerate repeats.
type tryTickerWake func(context.Context, tickerWake) bool
