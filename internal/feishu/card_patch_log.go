package feishu

import (
	"context"

	"go.uber.org/zap"
)

type cardPatchObserverKey struct{}

type cardPatchObserver func(attempt int, outcome string, status int, apiCode *int)

// The shared PATCH caller reports only calls it actually made; callers supply
// the context needed to correlate each result with the card and operation.
func withCardPatchObserver(ctx context.Context, observe cardPatchObserver) context.Context {
	return context.WithValue(ctx, cardPatchObserverKey{}, observe)
}

func cardPatchFields(attempt, status int, apiCode *int) []zap.Field {
	fields := []zap.Field{zap.Int("delivery_attempt", attempt)}
	if status != 0 {
		fields = append(fields, zap.Int("http_status", status))
	}
	if apiCode != nil {
		fields = append(fields, zap.Int("api_code", *apiCode))
	}
	return fields
}
