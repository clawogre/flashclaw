package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite/single"
)

func TestWorkspaceRollupsResumeHoles(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := single.Open(ctx, filepath.Join(root, single.Filename))
	require.NoError(t, err)
	defer store.Close()
	var sources []string
	fail := true
	worker, err := Open(root, "", nil, nil, func(_ context.Context, _ string, payload string) (string, error) {
		var input rollupInput
		require.NoError(t, json.Unmarshal([]byte(payload), &input))
		sources = append(sources, input.Source)
		if fail && input.Source == "2026-12-02.md" {
			return "", context.DeadlineExceeded
		}
		return noChange, nil
	}, zap.NewNop(), WithoutTelegramQueue())
	require.NoError(t, err)
	defer worker.Close()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, worker.ActivateWorkspaceRollups(ctx, store, "UTC", start, func(context.Context) ([]string, error) {
		return nil, nil
	}))
	for _, name := range []string{"2026-12-02.md", "2026-12-03.md", "2026-11-w49.md", "2026-11-w48.md"} {
		require.NoError(t, worker.files.WriteFile(name, []byte("Archived notes"), 0600))
	}
	worker.rollups(ctx, start.AddDate(0, 0, 7))
	require.Equal(t, []string{"2026-12-02.md", "2026-12-03.md"}, sources)
	done, err := store.RollupResult(ctx, "day_to_week", "2026-12-03")
	require.NoError(t, err)
	assert.Equal(t, "no_change", done)
	month, err := store.RollupResult(ctx, "week_to_month", "2026-11-30")
	require.NoError(t, err)
	assert.Empty(t, month)
	fail = false
	worker.rollups(ctx, start.AddDate(0, 0, 8))
	require.Equal(t, []string{"2026-12-02.md", "2026-12-03.md", "2026-12-02.md", "2026-11-w49.md"}, sources)
	month, err = store.RollupResult(ctx, "week_to_month", "2026-11-30")
	require.NoError(t, err)
	assert.Equal(t, "no_change", month)
}
