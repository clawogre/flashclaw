package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

func TestRollupFileLogShowsFailurePublicationAndExistingCheckpoint(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	const contents = "private rollup content"
	fail := true
	w, err := Open(t.TempDir(), "", func(_ context.Context, kind, _ string) (string, error) {
		if kind == "week" && fail {
			return "", context.DeadlineExceeded
		}
		if kind == "week" {
			return contents, nil
		}
		return noChange, nil
	}, daily.Logger())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, w.Close()) })
	activateTestRollups(t, w, "2026-12-01")
	const day, recovered, week, month = "2026-12-02.md", "2026-12-03.md", "2026-11-w49.md", "2026-11.md"
	require.NoError(t, w.files.WriteFile(day, []byte(contents), 0600))
	require.Error(t, w.workspaceRollup(ctx, "week", day, week))
	fail = false
	require.NoError(t, w.workspaceRollup(ctx, "week", day, week))
	require.NoError(t, w.workspaceRollup(ctx, "week", day, week))
	body, err := w.files.ReadFile(week)
	require.NoError(t, err)
	require.NoError(t, publishWorkspaceBlock(w.files, week, "week "+recovered, string(body), contents))
	require.NoError(t, w.workspaceRollup(ctx, "week", recovered, week))
	require.NoError(t, w.workspaceRollup(ctx, "month", week, month))
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	bySource := make(map[string][]string)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), contents)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var row map[string]string
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] != "memory rollup" {
				continue
			}
			if row["rollup_kind"] == "month" {
				assert.Equal(t, month, row["target"])
			} else {
				assert.Equal(t, week, row["target"])
			}
			outcome := row["outcome"]
			if outcome == "" {
				outcome = row["stage_status"]
			}
			bySource[row["source"]] = append(bySource[row["source"]], row["stage"]+":"+outcome+":"+row["checkpoint_result"])
		}
	}
	assert.Equal(t, map[string][]string{
		day: {"checkpoint:pending:", "summarize:started:", "summary_request:failed:", "checkpoint:pending:", "summarize:started:",
			"publication:appended:", "checkpoint:advanced:appended", "checkpoint:already_complete:appended"},
		recovered: {"checkpoint:pending:", "publication:reused_existing_marker:", "checkpoint:advanced:appended"},
		week:      {"checkpoint:pending:", "summarize:started:", "publication:no_change:", "checkpoint:advanced:no_change"},
	}, bySource)
}

func TestRollupFileLogSeparatesConflictFromUnconfirmedDurability(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, reason string
		conflict              bool
	}{
		{"target changed", "not_published", "target_changed", true},
		{"directory sync failed", "durability_unconfirmed", "directory_sync_failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const source, target = "2026-12-02.md", "2026-11-w49.md"
			const private = "synthetic private note"
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, daily.Close()) })
			var w *Worker
			w, err = Open(t.TempDir(), "", func(context.Context, string, string) (string, error) {
				if tc.conflict {
					require.NoError(t, w.files.WriteFile(target, []byte(private), 0600))
				}
				return private, nil
			}, daily.Logger())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, w.Close()) })
			activateTestRollups(t, w, "2026-12-01")
			require.NoError(t, w.files.WriteFile(source, []byte(private), 0600))
			synced := false
			err = w.workspaceRollupWithSync(t.Context(), "week", source, target, func(root *os.Root) error {
				synced = true
				body, err := root.ReadFile(target)
				require.NoError(t, err)
				assert.Contains(t, string(body), markerLine("week "+source))
				return &os.PathError{Op: "sync", Path: private, Err: syscall.EIO}
			})
			require.ErrorContains(t, err, "append_period")
			assert.Equal(t, !tc.conflict, synced)
			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			var publishes []map[string]any
			for _, path := range paths {
				body, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.NotContains(t, string(body), private)
				assert.NotContains(t, string(body), `"outcome":"advanced"`)
				for line := range strings.SplitSeq(strings.TrimSpace(string(body)), "\n") {
					if line == "" {
						continue
					}
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					if row["msg"] == "memory rollup" && row["stage"] == "publication" {
						publishes = append(publishes, row)
					}
				}
			}
			require.Len(t, publishes, 1)
			assert.Equal(t, tc.outcome, publishes[0]["outcome"])
			assert.Equal(t, tc.reason, publishes[0]["reason"])
			if synced {
				assert.Equal(t, float64(syscall.EIO), publishes[0]["errno"])
			}
		})
	}
}

func TestRollupFileLogExplainsUpstreamDeferralAndRecovery(t *testing.T) {
	const (
		day     = "2026-12-06"
		week    = "2026-11-w49.md"
		month   = "2026-11.md"
		private = "private synthetic rollup source"
	)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	w, err := Open(t.TempDir(), "", func(context.Context, string, string) (string, error) {
		return noChange, nil
	}, daily.Logger())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, w.Close()) })
	activateTestRollups(t, w, "2026-12-02")
	dailyPending := true
	w.workspaceRollups.recoverDaily = func(context.Context) ([]string, error) {
		if dailyPending {
			return []string{day}, nil
		}
		return nil, nil
	}
	for _, name := range []string{day + ".md", week} {
		require.NoError(t, w.files.WriteFile(name, []byte(private), 0600))
	}
	today := time.Date(2026, time.December, 7, 0, 0, 0, 0, w.loc)
	w.rollups(ctx, today)
	dailyPending = false
	w.rollups(ctx, today)

	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	var steps []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), private)
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var row map[string]string
			require.NoError(t, json.Unmarshal([]byte(line), &row))
			if row["msg"] != "memory rollup" {
				continue
			}
			steps = append(steps, strings.Join([]string{row["source"], row["target"], row["stage"], row["outcome"], row["reason"]}, ":"))
		}
	}
	weekStage, monthStage := day+".md:"+week+":", week+":"+month+":"
	assert.Equal(t, []string{
		weekStage + "selection:deferred:daily_publication_pending", monthStage + "selection:deferred:weekly_inputs_incomplete",
		weekStage + "checkpoint:pending:", weekStage + "summarize:started:", weekStage + "publication:no_change:", weekStage + "checkpoint:advanced:",
		monthStage + "checkpoint:pending:", monthStage + "summarize:started:", monthStage + "publication:no_change:", monthStage + "checkpoint:advanced:",
	}, steps)
}
