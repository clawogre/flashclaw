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
// callback must atomically verify that exact batch and save its turn.
// An empty input means no events were available.
type PrepareTickerBatch func(context.Context, Key, int) (input string, commit func(context.Context) (int64, error), err error)

type tickerRequestAckKey struct{}

type tickerRequestAck struct {
	acknowledge func(context.Context) error
}

// OnTickerRequestAccepted registers the durable acknowledgement for a batch
// already recorded in history. Until then the queue remains replayable.
func OnTickerRequestAccepted(ctx context.Context, acknowledge func(context.Context) error) bool {
	if state, _ := ctx.Value(tickerRequestAckKey{}).(*tickerRequestAck); state != nil {
		state.acknowledge = acknowledge
		return true
	}
	return false
}

// AcknowledgeTickerRequest runs after a successful provider round.
func AcknowledgeTickerRequest(ctx context.Context) error {
	state, _ := ctx.Value(tickerRequestAckKey{}).(*tickerRequestAck)
	if state == nil || state.acknowledge == nil {
		return nil
	}
	work, release := keepDispatchedWork(ctx)
	defer release()
	if err := state.acknowledge(work); err != nil {
		return &sessionError{ErrHistory, "acknowledge timer request", err}
	}
	state.acknowledge = nil
	return nil
}

type tickerRequestProbeKey struct{}

// WithTickerRequestProbe supplies a provider's local encoder check for a
// candidate timer user message. ErrTickerRequestRoom means it does not fit.
func WithTickerRequestProbe(ctx context.Context, probe func(string) error) context.Context {
	return context.WithValue(ctx, tickerRequestProbeKey{}, probe)
}

// TickerRequestProbe returns the encoder check for the current request.
func TickerRequestProbe(ctx context.Context) func(string) error {
	probe, _ := ctx.Value(tickerRequestProbeKey{}).(func(string) error)
	return probe
}

type tickerRequestRecovery func(func() ([]byte, error)) ([]byte, error)

func retryTickerRequest(recoverRoom tickerRequestRecovery, body []byte, err error, retry func() ([]byte, error)) ([]byte, error) {
	first := true
	return recoverRoom(func() ([]byte, error) {
		if first {
			first = false
			return body, err
		}
		return retry()
	})
}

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
// serializes the request. The optional recovery callback can compact prior
// history and retry sizing before any timer batch is appended.
func PrepareModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error), recoverTickerRoom ...tickerRequestRecovery) ([]byte, error) {
	var recoverRoom tickerRequestRecovery
	if len(recoverTickerRoom) != 0 {
		recoverRoom = recoverTickerRoom[0]
	}
	if gate, _ := ctx.Value(tickerFirstRequestKey{}).(*tickerFirstRequestGate); gate != nil && !gate.dispatched {
		if gate.err != nil {
			return nil, gate.err
		}
		if gate.commit != nil || encodeBatch == nil {
			gate.err = errors.New("invalid timer request preparation")
			return nil, gate.err
		}
		body, err := gate.prepareRequest(ctx, maxBytes, appendUser, encode, encodeBatch, recoverRoom)
		if !errors.Is(err, ErrTickerRequestRoom) {
			gate.err = err
		}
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
	takeTicker := func(ctx context.Context, room int) (string, error) {
		// The recorded store measures complete events, even below the
		// conservative estimate for one ordinary event.
		minBatch := 0
		if ctx.Value(tickerRequestAckKey{}) != nil {
			minBatch = 1
		}
		return takeTickerInput(ctx, room, minBatch)
	}
	for _, take := range [...]func(context.Context, int) (string, error){takeTicker, TakeShellCompletionInput} {
		input, err := take(ctx, maxBytes()-len(body))
		if errors.Is(err, ErrTickerRequestRoom) {
			if recoverRoom != nil {
				recovered, retryErr := retryTickerRequest(recoverRoom, body, err, func() ([]byte, error) {
					next, err := encodeBatch()
					if err != nil {
						return nil, err
					}
					input, err = take(ctx, maxBytes()-len(next))
					return next, err
				})
				if recovered != nil {
					body = recovered
				}
				if retryErr != nil && !errors.Is(retryErr, ErrTickerRequestRoom) {
					return nil, retryErr
				}
			}
			err = nil
		}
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

func (gate *tickerFirstRequestGate) prepareRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode, encodeBatch func() ([]byte, error), recoverRoom tickerRequestRecovery) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := encode()
	if err != nil {
		return nil, err
	}
	var input string
	var commit func(context.Context) error
	prepare := func(body []byte) error {
		room := maxBytes() - len(body)
		limit := min(tickerRequestLimit(room), maxRecordedTickerEvents)
		if TickerRequestProbe(ctx) != nil {
			limit = maxRecordedTickerEvents
		}
		var err error
		input, commit, err = gate.prepare(withTickerRequestRoom(ctx, room), max(1, limit))
		return err
	}
	err = prepare(body)
	if errors.Is(err, ErrTickerRequestRoom) && recoverRoom != nil {
		_, err = retryTickerRequest(recoverRoom, body, err, func() ([]byte, error) {
			next, err := encodeBatch()
			if err != nil {
				return nil, err
			}
			return next, prepare(next)
		})
	}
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
	if limit := maxBytes(); len(body) > limit {
		return nil, &RequestBudgetExceeded{Cause: ErrTickerRequestRoom, Check: "ticker_request_wire", Unit: "bytes", Value: int64(len(body)), Limit: int64(limit)}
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
