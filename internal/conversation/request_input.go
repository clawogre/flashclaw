package conversation

import (
	"context"
	"errors"
)

var (
	ErrTickerNoEvents    = errors.New("no pending timer events")
	ErrTickerRequestRoom = errors.New("insufficient request room for a timer event")
)

// PrepareTickerBatch reads an ordered batch without claiming it. The commit
// callback must atomically verify and consume that exact batch and save its
// turn. An empty input means no events were available.
type PrepareTickerBatch func(context.Context, Key, int) (input string, commit func(context.Context) (int64, error), err error)

type tickerFirstRequestKey struct{}

type tickerFirstRequestGate struct {
	prepare    func(context.Context, int) (string, func(context.Context) error, error)
	commit     func(context.Context) error
	err        error
	dispatched bool
}

func withTickerFirstRequestGate(ctx context.Context, prepare func(context.Context, int) (string, func(context.Context) error, error)) context.Context {
	return context.WithValue(ctx, tickerFirstRequestKey{}, &tickerFirstRequestGate{prepare: prepare})
}

// PrepareModelRequest appends newly available inputs in priority order before
// an inference request. The provider owns the user-role encoding and enforces
// its request size limit. Event sources receive the remaining encoded budget.
// Providers supporting deferred timer turns supply a batch encoder that only
// serializes the request. It must not perform history recovery or I/O.
func PrepareModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error)) ([]byte, error) {
	if gate, _ := ctx.Value(tickerFirstRequestKey{}).(*tickerFirstRequestGate); gate != nil && !gate.dispatched {
		if gate.err != nil {
			return nil, gate.err
		}
		if gate.commit != nil || encodeBatch == nil {
			gate.err = errors.New("invalid timer request preparation")
			return nil, gate.err
		}
		body, err := gate.prepareRequest(ctx, maxBytes, appendUser, encode, encodeBatch)
		gate.err = err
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

func (gate *tickerFirstRequestGate) prepareRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := encode()
	if err != nil {
		return nil, err
	}
	room := maxBytes() - len(body)
	limit := min(tickerRequestLimit(room), maxRecordedTickerEvents)
	if limit == 0 {
		return nil, ErrTickerRequestRoom
	}
	input, commit, err := gate.prepare(withTickerRequestRoom(ctx, room), limit)
	if err != nil {
		return nil, err
	}
	if input == "" {
		return nil, ErrTickerNoEvents
	}
	if commit == nil {
		return nil, errors.New("missing timer dispatch callback")
	}
	appendUser([]string{input})
	body, err = encodeBatch()
	if err != nil {
		return nil, err
	}
	if len(body) > maxBytes() {
		return nil, ErrTickerRequestRoom
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gate.commit = commit
	return body, nil
}

// HasTickerFirstRequestGate tells a provider that its initial messages are
// history and the current input will be supplied during request preparation.
func HasTickerFirstRequestGate(ctx context.Context) bool {
	gate, _ := ctx.Value(tickerFirstRequestKey{}).(*tickerFirstRequestGate)
	return gate != nil && !gate.dispatched
}

func commitPreparedTickerRequest(ctx context.Context) error {
	gate, _ := ctx.Value(tickerFirstRequestKey{}).(*tickerFirstRequestGate)
	if gate == nil || gate.dispatched {
		return nil
	}
	if gate.err != nil {
		return gate.err
	}
	if gate.commit == nil {
		gate.err = errors.New("timer inference request was not prepared")
		return gate.err
	}
	gate.err = gate.commit(ctx)
	gate.dispatched = gate.err == nil
	return gate.err
}
