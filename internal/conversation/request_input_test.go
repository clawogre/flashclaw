package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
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
			}, nil)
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
