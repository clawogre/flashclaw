package conversation

import (
	"context"
	"errors"
)

var (
	ErrFeishuTickerNoEvents    = errors.New("no pending Feishu timer events")
	ErrFeishuTickerRequestRoom = errors.New("insufficient request room for a Feishu timer event")
)

type feishuTickerFirstRequestKey struct{}

type feishuTickerFirstRequestGate struct {
	claim    func(context.Context, int) (string, error)
	err      error
	released bool
}

// WithFeishuTickerFirstRequestGate binds a trusted claim for an already verified
// conversation mapping. The callback commits up to the supplied limit and
// returns the exact Feishu timer envelope it committed, or an empty string if
// no events were pending. The caller supplies base history without a current
// user message and must keep pre-claim encoding free of inference.
// Use the returned context for one serial provider loop and bind a fresh context
// for a new wake after any preparation failure.
func WithFeishuTickerFirstRequestGate(ctx context.Context, claim func(context.Context, int) (string, error)) context.Context {
	return context.WithValue(ctx, feishuTickerFirstRequestKey{}, &feishuTickerFirstRequestGate{claim: claim})
}

// PrepareModelRequest appends newly available inputs in priority order before
// an inference request. The provider owns the user-role encoding and enforces
// its request size limit. Event sources receive the remaining encoded budget.
func PrepareModelRequest(ctx context.Context, maxBytes func() int, appendUser func([]string), encode func() ([]byte, error)) ([]byte, error) {
	if gate, _ := ctx.Value(feishuTickerFirstRequestKey{}).(*feishuTickerFirstRequestGate); gate != nil && !gate.released {
		if gate.err != nil {
			return nil, gate.err
		}
		body, err := gate.prepare(ctx, maxBytes, appendUser, encode)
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

func (gate *feishuTickerFirstRequestGate) prepare(ctx context.Context, maxBytes func() int, appendUser func([]string), encode func() ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := encode()
	if err != nil {
		return nil, err
	}
	limit := min(tickerRequestLimit(maxBytes()-len(body)), maxRecordedFeishuTickerEvents)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit == 0 {
		return nil, ErrFeishuTickerRequestRoom
	}
	if gate.claim == nil {
		return nil, errors.New("missing Feishu timer claim callback")
	}
	envelope, err := gate.claim(ctx, limit)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if envelope == "" {
		return nil, ErrFeishuTickerNoEvents
	}
	appendUser([]string{envelope})
	body, err = encode()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return body, nil
}
