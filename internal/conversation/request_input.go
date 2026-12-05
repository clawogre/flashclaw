package conversation

import (
	"context"
	"errors"
)

var (
	ErrTickerNoEvents    = errors.New("no pending timer events")
	ErrTickerRequestRoom = errors.New("insufficient request room for a timer event")
)

type tickerFirstRequestKey struct{}

type tickerFirstRequestGate struct {
	claim    func(context.Context, int, func(string) error) error
	err      error
	released bool
}

// withTickerFirstRequestGate binds one serial provider loop to a deferred
// claim. The claim validates the encoded batch before committing it.
func withTickerFirstRequestGate(ctx context.Context, claim func(context.Context, int, func(string) error) error) context.Context {
	return context.WithValue(ctx, tickerFirstRequestKey{}, &tickerFirstRequestGate{claim: claim})
}

// PrepareModelRequest appends newly available inputs in priority order before
// an inference request. The provider owns the user-role encoding and enforces
// its request size limit. Event sources receive the remaining encoded budget.
// Providers supporting deferred timer turns supply a batch encoder that only
// serializes the request. It must not perform history recovery or I/O.
func PrepareModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error)) ([]byte, error) {
	if gate, _ := ctx.Value(tickerFirstRequestKey{}).(*tickerFirstRequestGate); gate != nil && !gate.released {
		if gate.err != nil {
			return nil, gate.err
		}
		if encodeBatch == nil {
			return nil, errors.New("timer requests require a batch encoder")
		}
		body, err := gate.prepare(ctx, maxBytes, appendUser, encode, encodeBatch)
		gate.err = err
		gate.released = err == nil
		return body, err
	}
	followUps, err := TakeFollowUps(ctx)
	if err != nil {
		return nil, err
	}
	appendUser(followUps)
	body, err := encode()
	if err != nil {
		return nil, err
	}
	for _, take := range [...]func(context.Context, int) (string, error){TakeTickerInput, TakeShellCompletionInput} {
		input, err := take(ctx, maxBytes()-len(body))
		if err != nil {
			return nil, err
		}
		if input == "" {
			continue
		}
		appendUser([]string{input})
		body, err = encode()
		if err != nil {
			return nil, err
		}
	}
	return body, nil
}

func (gate *tickerFirstRequestGate) prepare(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := encode()
	if err != nil {
		return nil, err
	}
	limit := min(tickerRequestLimit(maxBytes()-len(body)), maxRecordedTickerEvents)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit == 0 {
		return nil, ErrTickerRequestRoom
	}
	if gate.claim == nil {
		return nil, errors.New("missing timer claim callback")
	}
	prepared := false
	err = gate.claim(ctx, limit, func(envelope string) error {
		if envelope == "" {
			return ErrTickerNoEvents
		}
		appendUser([]string{envelope})
		body, err = encodeBatch()
		if err != nil {
			return err
		}
		if len(body) > maxBytes() {
			return ErrTickerRequestRoom
		}
		prepared = true
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	if !prepared {
		return nil, ErrTickerNoEvents
	}
	return body, ctx.Err()
}

// HasTickerFirstRequestGate tells a provider that its initial messages are
// history and the current input will be supplied during request preparation.
func HasTickerFirstRequestGate(ctx context.Context) bool {
	gate, _ := ctx.Value(tickerFirstRequestKey{}).(*tickerFirstRequestGate)
	return gate != nil && !gate.released
}
