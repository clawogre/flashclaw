package memory

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
