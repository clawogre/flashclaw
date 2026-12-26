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
			ctx := WithUserInputFollowUpSource(t.Context(), func() ([]UserInput, error) {
				return []UserInput{{Text: follow}}, step("follow-up")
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
			body, err := prepareTextModelRequest(ctx, func() int { return tc.room }, func(batch []string) {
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

func TestQueuedCompactKeepsDequeuedBatchFixed(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failure=%t", fail), func(t *testing.T) {
			var reported []error
			ctx, mark := WithBatchCompact(t.Context(), func(err error) { reported = append(reported, err) })
			pending := []UserInput{{Text: "report"}, {Text: "page three"}}
			drains := 0
			ctx = WithUserInputFollowUpSource(ctx, func() ([]UserInput, error) {
				drains++
				batch := pending
				pending = nil
				if drains == 1 {
					mark()
				}
				return batch, nil
			})
			prefix := "old"
			failure := errors.New("summary unavailable")
			ctx = context.WithValue(ctx, requestRecoveryKey{}, requestRecovery{compact: func() ([]Message, error) {
				// This message arrives after the immutable batch was taken but before transport.
				pending = append(pending, UserInput{Text: "during compaction"})
				if fail {
					return nil, failure
				}
				return []Message{{Role: "system", Content: "summary"}}, nil
			}})
			ctx = WithPrefixEditor(ctx, func(messages []Message) error { prefix = messages[0].Content; return nil })
			var got []string
			body, err := prepareTextModelRequest(ctx, func() int { return 1 << 20 }, func(batch []string) { got = append(got, batch...) }, func() ([]byte, error) { return []byte(prefix), nil }, nil)
			wantPrefix := "summary"
			var wantErr error
			if fail {
				wantPrefix = "old"
				wantErr = failure
			}
			if err != nil || string(body) != wantPrefix || !slices.Equal(got, []string{"report", "page three"}) || drains != 1 || len(reported) != 1 || !errors.Is(reported[0], wantErr) {
				t.Fatalf("body=%q inputs=%v drains=%d report=%v err=%v", body, got, drains, reported, err)
			}
			next, err := takeTextFollowUps(ctx)
			if err != nil || !slices.Equal(next, []string{"during compaction"}) {
				t.Fatalf("next batch=%v err=%v", next, err)
			}
		})
	}
}

func TestPreparedTimerDispatchAdmission(t *testing.T) {
	failure := errors.New("fixture durable gate rejected")
	for _, scenario := range []string{"unprepared", "canceled", "rejected", "admitted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			commits := 0
			ctx = withTickerFirstRequestGate(ctx, func(context.Context, int) (string, func(context.Context) error, error) {
				return "fixture batch", func(context.Context) error {
					commits++
					if scenario == "rejected" {
						return failure
					}
					return nil
				}, nil
			})
			if scenario != "unprepared" {
				var wire string
				encode := func() ([]byte, error) { return []byte(wire), nil }
				body, err := prepareTextModelRequest(ctx, func() int { return 1 << 20 }, func(batch []string) {
					wire += strings.Join(batch, "")
				}, encode, encode)
				if err != nil || string(body) != "fixture batch" || commits != 0 {
					t.Fatalf("prepare = %q, %v, commits %d", body, err, commits)
				}
			}
			if scenario == "canceled" {
				cancel()
			}
			dispatch, release, err := DispatchModelRequest(ctx)
			if release != nil {
				defer release()
			}
			switch scenario {
			case "unprepared":
				if dispatch != nil || err == nil || commits != 0 {
					t.Fatalf("unprepared dispatch = %v, commits %d", err, commits)
				}
			case "canceled":
				if dispatch != nil || !errors.Is(err, context.Canceled) || commits != 0 {
					t.Fatalf("canceled dispatch = %v, commits %d", err, commits)
				}
			case "rejected":
				if dispatch != nil || !errors.Is(err, failure) || commits != 1 {
					t.Fatalf("rejected dispatch = %v, commits %d", err, commits)
				}
				_, _, err = DispatchModelRequest(ctx)
				if !errors.Is(err, failure) || commits != 1 {
					t.Fatalf("repeated rejection = %v, commits %d", err, commits)
				}
			case "admitted":
				if dispatch == nil || err != nil || commits != 1 {
					t.Fatalf("admitted dispatch = %v, commits %d", err, commits)
				}
				_, again, err := DispatchModelRequest(ctx)
				if again != nil {
					defer again()
				}
				if err != nil || commits != 1 {
					t.Fatalf("continuation dispatch = %v, commits %d", err, commits)
				}
			}
		})
	}
}
