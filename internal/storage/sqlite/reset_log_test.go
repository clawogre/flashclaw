package sqlite

import (
	"encoding/json"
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
	"flashclaw/internal/tracing"
)

func TestResetFileLogShowsCommittedScopeAndRollback(t *testing.T) {
	ctx := t.Context()
	store, _ := fixtureStore(t)
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	logCtx := servicelog.WithLogger(ctx, daily.Logger())

	bind := func(channel, thread string, key conversation.Key) *TextHistory {
		t.Helper()
		h, err := store.BindTextHistory(ctx, Identity{Channel: channel, Connector: "connection", Principal: "owner",
			ChatKind: "group", Chat: "group", Thread: thread}, nil, key, allowFixture, false)
		require.NoError(t, err)
		return h
	}
	target := bind("telegram", "topic:7", conversation.Key{ChatID: -100, ThreadID: 7})
	foreign := bind("telegram", "topic:9", conversation.Key{ChatID: -100, ThreadID: 9})
	empty := bind("feishu", "root", conversation.Key{})
	const privateBody = "private reset fixture body"
	seed := func(h *TextHistory, prefix string, extraTicker bool) int64 {
		t.Helper()
		scope := h.scope
		require.NoError(t, store.SetTicker(ctx, scope, conversation.Ticker{
			Name: "due", Description: privateBody, IntervalMinutes: 3, NextAt: fixtureTime,
		}))
		count, err := store.FireTickers(ctx, scope, fixtureTime, 8)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		if extraTicker {
			require.NoError(t, store.SetTicker(ctx, scope, conversation.Ticker{
				Name: "future", Description: privateBody, IntervalMinutes: 3, NextAt: fixtureTime.Add(time.Hour),
			}))
		}
		require.NoError(t, store.StartJob(ctx, scope, 0, prefix+"-running", privateBody))
		require.NoError(t, store.StartJob(ctx, scope, 0, prefix+"-exited", privateBody))
		require.NoError(t, store.FinishJob(ctx, scope, 0, conversation.ShellJob{
			ID: prefix + "-exited", State: conversation.ShellExited, ExitCode: new(0), Stdout: privateBody,
		}))
		turn, err := h.BeginTurn(ctx, h.key, privateBody)
		require.NoError(t, err)
		return turn
	}
	targetTurn := seed(target, "target", true)
	foreignTurn := seed(foreign, "foreign", false)
	previousSession, err := store.sessionID(ctx, target.scope)
	require.NoError(t, err)

	reset := func(h *TextHistory, commandTurn string) error {
		ctx, turn := tracing.StartTurn(logCtx, "fixture.new", commandTurn)
		err := conversation.New(nil, h, h.key).Reset(ctx)
		turn.End(err)
		return err
	}
	// Fail late, after the generation switch and both timer deletions. Retrying
	// must report the original generation and still find all of that work.
	_, err = store.db.ExecContext(ctx, `CREATE TRIGGER reject_reset_job BEFORE UPDATE ON shell_jobs
		WHEN OLD.job_id = 'target-running' BEGIN SELECT RAISE(ABORT, 'fixture reset failure'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, reset(target, "reset-fails"), "fixture reset failure")
	_, err = store.db.ExecContext(ctx, "DROP TRIGGER reject_reset_job")
	require.NoError(t, err)
	require.NoError(t, reset(target, "reset-commits"))
	require.NoError(t, reset(target, "reset-again"))
	require.NoError(t, reset(empty, "reset-empty"))
	require.NoError(t, reset(foreign, "reset-other-topic"))

	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var rows []map[string]any
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), privateBody)
		assert.NotContains(t, string(data), previousSession)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] == "conversation reset" {
				rows = append(rows, row)
			}
		}
	}
	require.Len(t, rows, 5)
	failed := rows[0]
	assert.Equal(t, "reset-fails", failed["turn_id"])
	assert.Equal(t, float64(target.scope.ID()), failed["conversation_id"])
	assert.Equal(t, "failed", failed["outcome"])
	assert.Equal(t, "reset_shell_jobs", failed["stage"])
	assert.Contains(t, failed["error"], "fixture reset failure")
	for _, field := range []string{"generation", "deleted_tickers", "deleted_ticker_events", "interrupted_shell_jobs", "cleared_shell_completions"} {
		assert.NotContains(t, failed, field)
	}
	for i, want := range []struct {
		turn                   string
		scope                  Scope
		old, jobs, plans, work int
		finished               int64
		session                bool
	}{
		{"reset-commits", target.scope, 0, 1, 2, 1, targetTurn, true},
		{"reset-again", target.scope, 1, 0, 0, 0, 0, false},
		{"reset-empty", empty.scope, 0, 0, 0, 0, 0, false},
		{"reset-other-topic", foreign.scope, 0, 1, 1, 1, foreignTurn, false},
	} {
		row := rows[i+1]
		assert.Equal(t, want.turn, row["turn_id"])
		assert.Equal(t, float64(want.scope.ID()), row["conversation_id"])
		assert.Equal(t, "committed", row["outcome"])
		assert.Equal(t, float64(want.old), row["previous_generation"])
		assert.Equal(t, float64(want.old+1), row["generation"])
		assert.Positive(t, row["archived_epoch_id"])
		assert.Equal(t, float64(want.finished), row["finished_running_turn_id"])
		assert.Equal(t, want.session, row["cleared_session_id"])
		assert.Equal(t, float64(want.plans), row["deleted_tickers"])
		assert.Equal(t, float64(want.work), row["deleted_ticker_events"])
		assert.Equal(t, float64(want.jobs), row["interrupted_shell_jobs"])
		assert.Equal(t, float64(want.jobs), row["cleared_shell_completions"])
	}
}
