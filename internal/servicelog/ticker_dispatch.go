package servicelog

import (
	"context"
	"sync"
)

type tickerDispatchKey struct{}

type tickerDispatchLog struct {
	mu      sync.Mutex
	pending []int64
}

// WithTickerDispatch tracks newly claimed events until the request carrying
// them reaches the model dispatch boundary. It does not affect claim or replay.
func WithTickerDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, tickerDispatchKey{}, new(tickerDispatchLog))
}

// RecordTickerDispatch registers a committed event for the next reply request.
func RecordTickerDispatch(ctx context.Context, eventID int64) {
	if log, _ := ctx.Value(tickerDispatchKey{}).(*tickerDispatchLog); log != nil {
		log.mu.Lock()
		log.pending = append(log.pending, eventID)
		log.mu.Unlock()
	}
}

func takeTickerDispatch(ctx context.Context) []int64 {
	if log, _ := ctx.Value(tickerDispatchKey{}).(*tickerDispatchLog); log != nil {
		log.mu.Lock()
		defer log.mu.Unlock()
		pending := log.pending
		log.pending = nil
		return pending
	}
	return nil
}
