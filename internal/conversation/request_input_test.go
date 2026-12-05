package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrepareModelRequest(t *testing.T) {
	const base, follow = "base", "user"
	const budget = len(base) + len(follow) + tickerEnvelopeWireBytes + maxTickerEventWireBytes
	const oneShellRoom = shellCompletionEnvelopeBytes + shellCompletionEventBytes
	timer := strings.Repeat("t", budget-len(base)-len(follow)-oneShellRoom)
	const shell = "shell"
	failure := errors.New("synthetic request preparation failure")
	ordered := []string{"follow-up", "encode 1", "timer", "encode 2", "shell", "encode 3"}
	for _, tc := range []struct {
		name           string
		failAt         string
		noEvents       bool
		room           int
		wantCalls      []string
		wantBody       string
		wantTimerLimit int
		wantShellLimit int
	}{
		{name: "ordered with revised budget", room: budget, wantCalls: ordered, wantBody: base + follow + timer + shell, wantTimerLimit: 1, wantShellLimit: 1},
		{name: "empty events do not re-encode", noEvents: true, room: budget, wantCalls: []string{"follow-up", "encode 1", "timer", "shell"}, wantBody: base + follow, wantTimerLimit: 1, wantShellLimit: maxShellCompletionBatch},
		{name: "follow-up uses available room before events", room: len(base) + oneShellRoom, wantCalls: ordered[:2], wantBody: base + follow},
		{name: "follow-up error", failAt: "follow-up", room: budget, wantCalls: ordered[:1]},
		{name: "initial encode error", failAt: "encode 1", room: budget, wantCalls: ordered[:2]},
		{name: "timer error", failAt: "timer", room: budget, wantCalls: ordered[:3], wantTimerLimit: 1},
		{name: "timer encode error", failAt: "encode 2", room: budget, wantCalls: ordered[:4], wantTimerLimit: 1},
		{name: "shell error", failAt: "shell", room: budget, wantCalls: ordered[:5], wantTimerLimit: 1, wantShellLimit: 1},
		{name: "shell encode error", failAt: "encode 3", room: budget, wantCalls: ordered, wantTimerLimit: 1, wantShellLimit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			step := func(stage string) error {
				calls = append(calls, stage)
				if tc.failAt == stage {
					return failure
				}
				return nil
			}
			ctx := WithFollowUpSource(t.Context(), func() ([]string, error) {
				return []string{follow}, step("follow-up")
			})
			var timerLimit, shellLimit int
			ctx = context.WithValue(ctx, tickerInputKey{}, func(_ context.Context, limit int) (string, error) {
				timerLimit = limit
				err := step("timer")
				if tc.noEvents || err != nil {
					return "", err
				}
				return timer, nil
			})
			ctx = context.WithValue(ctx, shellCompletionInputKey{}, func(limit int) (string, error) {
				shellLimit = limit
				err := step("shell")
				if tc.noEvents || err != nil {
					return "", err
				}
				return shell, nil
			})
			wire := base
			encodes := 0
			body, err := PrepareModelRequest(ctx, func() int { return tc.room }, func(batch []string) {
				wire += strings.Join(batch, "")
			}, func() ([]byte, error) {
				encodes++
				return []byte(wire), step(fmt.Sprintf("encode %d", encodes))
			})
			var wantErr error
			if tc.failAt != "" {
				wantErr = failure
			}
			if err != wantErr || string(body) != tc.wantBody {
				t.Errorf("body bytes = %d, error = %v; want %d, %v", len(body), err, len(tc.wantBody), wantErr)
			}
			if !slices.Equal(calls, tc.wantCalls) {
				t.Errorf("calls = %v, want %v", calls, tc.wantCalls)
			}
			if timerLimit != tc.wantTimerLimit || shellLimit != tc.wantShellLimit {
				t.Errorf("timer/shell limits = %d/%d, want %d/%d", timerLimit, shellLimit, tc.wantTimerLimit, tc.wantShellLimit)
			}
		})
	}
}

func TestPrepareFeishuTickerFirstRequest(t *testing.T) {
	const base = "history"
	const budget = len(base) + tickerEnvelopeWireBytes + maxTickerEventWireBytes
	envelope := FeishuTickerInput([]TickerEvent{{Name: "report", Description: "check \"report\""}})
	ctx := WithFollowUpSource(t.Context(), func() ([]string, error) {
		return []string{"follow-up"}, nil
	})
	ctx = context.WithValue(ctx, tickerInputKey{}, func(context.Context, int) (string, error) {
		return "ticker-append", nil
	})
	ctx = context.WithValue(ctx, shellCompletionInputKey{}, func(int) (string, error) {
		return "shell", nil
	})
	var limits []int
	ctx = WithFeishuTickerFirstRequestGate(ctx, func(_ context.Context, limit int) (string, error) {
		limits = append(limits, limit)
		return envelope, nil
	})
	wire := base
	var encoded, userInputs []string
	appendUser := func(batch []string) {
		userInputs = append(userInputs, batch...)
		wire += strings.Join(batch, "")
	}
	encode := func() ([]byte, error) {
		encoded = append(encoded, wire)
		return []byte(wire), nil
	}
	body, err := PrepareModelRequest(ctx, func() int { return budget }, appendUser, encode)
	require.NoError(t, err)
	assert.Equal(t, []byte(base+envelope), body)
	assert.Equal(t, []string{base, base + envelope}, encoded)
	assert.Equal(t, []string{envelope}, userInputs)

	wire += "tool-result"
	body, err = PrepareModelRequest(ctx, func() int { return 1 << 20 }, appendUser, encode)
	require.NoError(t, err)
	assert.Equal(t, []byte(base+envelope+"tool-resultfollow-upticker-appendshell"), body)
	assert.Equal(t, []string{envelope, "follow-up", "ticker-append", "shell"}, userInputs)
	assert.Len(t, encoded, 5)
	assert.Equal(t, []int{1}, limits)
}

func TestPrepareFeishuTickerFirstRequestStopsDispatch(t *testing.T) {
	const base = "history"
	const budget = len(base) + tickerEnvelopeWireBytes + maxTickerEventWireBytes
	envelope := FeishuTickerInput([]TickerEvent{{Name: "report", Description: "check report"}})
	claimErr := errors.New("synthetic queue error")
	encodeErr := errors.New("synthetic encode error")
	for _, tc := range []struct {
		name        string
		wantErr     error
		budget      int
		claimResult string
		claimErr    error
		wantLimit   int
		wantAppends int
		failEncode  int
		cancelAt    int
		wantEncodes int
	}{
		{name: "no events", wantErr: ErrFeishuTickerNoEvents, budget: budget, wantLimit: 1, wantEncodes: 1},
		{name: "one byte short", wantErr: ErrFeishuTickerRequestRoom, budget: budget - 1, wantEncodes: 1},
		{name: "batch cap", wantErr: ErrFeishuTickerNoEvents, budget: 1 << 20, wantLimit: maxRecordedFeishuTickerEvents, wantEncodes: 1},
		{name: "pre-claim cancellation", wantErr: context.Canceled, budget: budget, cancelAt: 1, wantEncodes: 1},
		{name: "callback error", wantErr: claimErr, budget: budget, claimResult: envelope, claimErr: claimErr, wantLimit: 1, wantEncodes: 1},
		{name: "base encode error", wantErr: encodeErr, budget: budget, failEncode: 1, wantEncodes: 1},
		{name: "post-claim encode error", wantErr: encodeErr, budget: budget, claimResult: envelope, wantLimit: 1, wantAppends: 1, failEncode: 2, wantEncodes: 2},
		{name: "post-claim cancellation", wantErr: context.Canceled, budget: budget, claimResult: envelope, wantLimit: 1, wantAppends: 1, cancelAt: 2, wantEncodes: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithFollowUpSource(t.Context(), func() ([]string, error) {
				t.Error("guarded request drained user follow-ups")
				return nil, nil
			})
			ctx = context.WithValue(ctx, tickerInputKey{}, func(context.Context, int) (string, error) {
				t.Error("guarded request drained ticker appends")
				return "", nil
			})
			ctx = context.WithValue(ctx, shellCompletionInputKey{}, func(int) (string, error) {
				t.Error("guarded request drained shell completions")
				return "", nil
			})
			var limits []int
			ctx = WithFeishuTickerFirstRequestGate(ctx, func(_ context.Context, limit int) (string, error) {
				limits = append(limits, limit)
				return tc.claimResult, tc.claimErr
			})
			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			encodes, appends := 0, 0
			wire := base
			appendUser := func(batch []string) {
				appends++
				wire += strings.Join(batch, "")
			}
			encode := func() ([]byte, error) {
				encodes++
				if encodes == tc.cancelAt {
					cancel()
				}
				if encodes == tc.failEncode {
					return []byte(wire), encodeErr
				}
				return []byte(wire), nil
			}
			body, err := PrepareModelRequest(requestCtx, func() int { return tc.budget }, appendUser, encode)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Nil(t, body)

			// Retry with a live context and ample room but the same gate.
			body, err = PrepareModelRequest(ctx, func() int { return 1 << 20 }, appendUser, encode)
			require.ErrorIs(t, err, tc.wantErr)
			assert.Nil(t, body)
			if tc.wantLimit == 0 {
				assert.Empty(t, limits)
			} else {
				assert.Equal(t, []int{tc.wantLimit}, limits)
			}
			assert.Equal(t, tc.wantAppends, appends)
			assert.Equal(t, tc.wantEncodes, encodes)
		})
	}
}
