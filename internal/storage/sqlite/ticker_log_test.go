package sqlite

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
)

func tickerLog(t *testing.T) (context.Context, func() []byte) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	return servicelog.WithLogger(t.Context(), daily.Logger()), func() []byte {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
		require.NoError(t, err)
		var raw []byte
		for _, path := range paths {
			body, err := os.ReadFile(path)
			require.NoError(t, err)
			raw = append(raw, body...)
		}
		return raw
	}
}

func TestFullTickerQueueLogsDueWorkButNotAnEmptyScan(t *testing.T) {
	store, _ := fixtureStore(t)
	scope := fixtureScope(t, store, "telegram", "root")
	plan := conversation.Ticker{Name: "fixture-plan", Description: "synthetic ticker", NextAt: fixtureTime, IntervalMinutes: 3}
	require.NoError(t, store.SetTicker(t.Context(), scope, plan))
	next := fixtureTime.Add(maxPendingEvents * 3 * time.Minute)
	n, err := store.FireTickers(t.Context(), scope, next.Add(-time.Nanosecond), maxPendingEvents)
	require.NoError(t, err)
	require.Equal(t, maxPendingEvents, n)
	ctx, read := tickerLog(t)
	n, err = store.FireTickers(ctx, scope, next.Add(-time.Nanosecond), 1)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, read())
	n, err = store.FireTickers(ctx, scope, next, 1)
	require.NoError(t, err)
	require.Zero(t, n)
	var row struct {
		Message string    `json:"msg"`
		Name    string    `json:"name"`
		Reason  string    `json:"reason"`
		Scope   int64     `json:"conversation_id"`
		At      time.Time `json:"scheduled_at"`
		Count   int       `json:"pending_events"`
		Limit   int       `json:"pending_limit"`
	}
	require.NoError(t, json.Unmarshal(read(), &row))
	assert.Equal(t, "ticker due occurrence deferred", row.Message)
	assert.Equal(t, plan.Name, row.Name)
	assert.Equal(t, "pending_queue_full", row.Reason)
	assert.Equal(t, scope.ID(), row.Scope)
	assert.True(t, next.Equal(row.At))
	assert.Equal(t, maxPendingEvents, row.Count)
	assert.Equal(t, maxPendingEvents, row.Limit)
	plans, err := store.ListTickers(ctx, scope)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	assert.True(t, next.Equal(plans[0].NextAt), "deferred work remains scheduled")
}

func TestTickerDeferralDoesNotCopyAComparisonToLaterEvents(t *testing.T) {
	short := TimerEvent{ID: 101, ScheduledAt: fixtureTime.UnixNano(), Name: "first", Description: "short", Command: new("fixture-command")}
	long := TimerEvent{ID: 102, ScheduledAt: fixtureTime.Add(time.Second).UnixNano(), Name: "second", Description: strings.Repeat("longer", 19)}
	events := []TimerEvent{short, long}
	h := &TextHistory{}
	for _, measured := range []bool{false, true} {
		t.Run(fmt.Sprintf("measured_%t", measured), func(t *testing.T) {
			ctx, read := tickerLog(t)
			calls := 0
			var actual int
			selected, err := h.fitTickerEvents(ctx, conversation.Key{}, EventTarget{}, events, func(input string) error {
				calls++
				assert.Contains(t, input, "short")
				assert.NotContains(t, input, "longer")
				actual = len(input)
				if !measured {
					return conversation.ErrTickerRequestRoom
				}
				return &conversation.RequestBudgetExceeded{Cause: conversation.ErrTickerRequestRoom, Check: "fixture_encoder", Unit: "bytes", Value: int64(actual), Limit: int64(actual - 1)}
			})
			require.ErrorIs(t, err, conversation.ErrTickerRequestRoom)
			assert.Empty(t, selected)
			assert.Equal(t, 1, calls)
			lines := bytes.Split(bytes.TrimSpace(read()), []byte("\n"))
			require.Len(t, lines, 2)
			assert.Contains(t, string(lines[0]), `"event_id":101`)
			assert.Contains(t, string(lines[0]), `"reason":"provider_request_probe_before_command"`)
			if measured {
				assert.Contains(t, string(lines[0]), fmt.Sprintf(`"budget_value":%d`, actual))
				assert.Contains(t, string(lines[0]), fmt.Sprintf(`"budget_limit":%d`, actual-1))
			} else {
				assert.NotContains(t, string(lines[0]), `"budget_value"`)
				assert.NotContains(t, string(lines[0]), `"needed_bytes"`)
			}
			assert.Contains(t, string(lines[1]), `"event_id":102`)
			assert.Contains(t, string(lines[1]), `"reason":"prior_event_deferred"`)
			assert.Contains(t, string(lines[1]), `"blocking_event_id":101`)
			assert.NotContains(t, string(lines[1]), `"budget_value"`)
			assert.NotContains(t, string(lines[1]), `"needed_bytes"`)
		})
	}
}

func TestTickerFileLogLinksDueOccurrenceToTimeoutReuseAndClaim(t *testing.T) {
	ctx, read := tickerLog(t)
	store, _ := fixtureStore(t)
	key := conversation.Key{ChatID: -100, ThreadID: 7}
	h, err := store.BindTextHistory(ctx, Identity{
		Channel: "telegram", Connector: "fixture", Principal: "owner", ChatKind: "group", Chat: "chat", Thread: "topic:7",
	}, nil, key, allowFixture, false)
	require.NoError(t, err)
	calls := 0
	h.runTickerCommand = func(context.Context, string) (conversation.TickerCommandResult, error) {
		calls++
		return conversation.TickerCommandResult{Status: "timeout", StartedAt: fixtureTime.Add(time.Second), Stdout: "fixture command output"}, nil
	}
	require.NoError(t, h.SetTicker(ctx, key, conversation.Ticker{Name: "fixture", Description: "fixture schedule",
		IntervalMinutes: 3, NextAt: fixtureTime, Command: new("fixture-command")}))
	count, err := store.FireTickers(ctx, h.scope, fixtureTime.Add(time.Second), 1)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	prepare := h.PrepareTickerTurn(nil)
	_, _, err = prepare(ctx, key, 1)
	require.NoError(t, err)
	_, commit, err := prepare(ctx, key, 1)
	require.NoError(t, err)
	require.NotNil(t, commit)
	turn, err := commit(ctx)
	require.NoError(t, err)
	assert.Positive(t, turn)
	assert.Equal(t, 1, calls)

	var steps []string
	var id int64
	raw := read()
	assert.NotContains(t, string(raw), "fixture command output")
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			Message   string    `json:"msg"`
			ID        int64     `json:"event_id"`
			Scheduled time.Time `json:"scheduled_at"`
			Processed time.Time `json:"processed_at"`
			Status    string    `json:"status"`
			Claimed   bool      `json:"claimed"`
			Turn      int64     `json:"sqlite_turn_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.Message == "ticker plan upsert finished" {
			continue
		}
		if row.Message == "ticker due occurrence processed" {
			id = row.ID
			assert.True(t, fixtureTime.Equal(row.Scheduled))
			assert.NotZero(t, row.Processed)
		} else if row.Message == "ticker command returned" || row.Message == "ticker command reused stored result" {
			assert.Equal(t, "timeout", row.Status)
		} else if row.Message == "ticker event claim finished" {
			assert.True(t, row.Claimed)
			assert.Equal(t, turn, row.Turn)
		}
		assert.Positive(t, id)
		assert.Equal(t, id, row.ID, "event ID must remain stable across stages")
		steps = append(steps, row.Message)
	}
	assert.Equal(t, []string{"ticker due occurrence processed", "ticker command started", "ticker command returned", "ticker command result saved",
		"ticker command reused stored result", "ticker event claim finished"}, steps)
}
