package sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestImportWorkspaceMemoryRollupProgress(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	legacy, err := Open(ctx, filepath.Join(dir, "legacy", "history.sqlite3"))
	require.NoError(t, err)
	defer legacy.Close()
	path := filepath.Join(dir, "workspace", "rollups.sqlite3")
	shared, err := Open(ctx, path)
	require.NoError(t, err)

	_, _, err = shared.ActivateMemoryRollups(ctx, "2026-12-05", "2026-11-30")
	require.NoError(t, err)
	require.NoError(t, shared.CompleteMemoryRollup(ctx, "week", "2026-12-05.md"))
	_, _, err = legacy.ActivateMemoryRollups(ctx, "2026-11-04", "2026-11-02")
	require.NoError(t, err)
	require.NoError(t, legacy.CompleteMemoryRollup(ctx, "week", "2026-11-04.md"))
	require.NoError(t, shared.ImportMemoryRollups(ctx, legacy))
	require.NoError(t, shared.ImportMemoryRollups(ctx, legacy))
	require.NoError(t, shared.Close())

	reopened, err := Open(ctx, path)
	require.NoError(t, err)
	defer reopened.Close()
	day, week, err := reopened.ActivateMemoryRollups(ctx, "2026-12-06", "2026-11-30")
	require.NoError(t, err)
	require.Equal(t, "2026-11-04", day)
	require.Equal(t, "2026-11-02", week)
	for _, source := range []string{"2026-11-04.md", "2026-12-05.md"} {
		complete, err := reopened.MemoryRollupDone(ctx, "week", source)
		require.NoError(t, err)
		require.True(t, complete)
	}
}
