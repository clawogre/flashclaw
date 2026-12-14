package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestWaitFileLogDistinguishesWakeTimeoutAndCancel(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	synctest.Test(t, func(t *testing.T) {
		// The logger's maintenance and writes must use the same clock. Opening
		// it outside the bubble lets real-time maintenance prune virtual-date logs.
		daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
		require.NoError(t, err)
		defer func() { assert.NoError(t, daily.Close()) }()
		ctx := servicelog.WithTurn(servicelog.WithLogger(t.Context(), daily.Logger()), "fixture-wait-turn")
		for _, reason := range []WaitReason{WaitFollowUp, WaitCommand, WaitTicker, WaitQueuedTurn, "timeout", "canceled"} {
			wait := func(ctx context.Context) WaitReason {
				if reason == "timeout" {
					<-ctx.Done()
					return ""
				}
				if reason == "canceled" {
					return ""
				}
				return reason
			}
			bound := WithFeishuWait(ctx, true, wait, nil, nil)
			if reason == "timeout" {
				bound = WithTelegramWait(ctx, wait)
			}
			ForTurn(bound, nil).Execute(bound, "wait_for", `{"seconds":1}`)
		}
	})
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var events []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row struct {
				Msg     string `json:"msg"`
				Turn    string `json:"turn_id"`
				Stage   string `json:"stage"`
				Channel string `json:"channel"`
				Reason  string `json:"reason"`
				Seconds int    `json:"seconds"`
				Elapsed int64  `json:"elapsed_ms"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row.Msg != "wait_for" {
				continue
			}
			assert.Equal(t, "fixture-wait-turn", row.Turn)
			assert.Equal(t, 1, row.Seconds)
			if row.Reason == "timeout" {
				assert.EqualValues(t, 1000, row.Elapsed)
			}
			events = append(events, row.Channel+":"+row.Stage+":"+row.Reason)
		}
	}
	assert.Equal(t, []string{"feishu:started:", "feishu:finished:follow_up", "feishu:started:", "feishu:finished:command",
		"feishu:started:", "feishu:finished:ticker", "feishu:started:", "feishu:finished:queued_turn", "telegram:started:",
		"telegram:finished:timeout", "feishu:started:", "feishu:finished:canceled"}, events)
}
