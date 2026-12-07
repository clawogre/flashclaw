package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite/single"
)

func TestRollupActivationAndProgressSurviveSQLiteReopen(t *testing.T) {
	ctx := t.Context()
	work := t.TempDir()
	path := filepath.Join(work, single.Filename)
	const zone = "Asia/Shanghai"
	loc, err := time.LoadLocation(zone)
	require.NoError(t, err)
	day := func(s string) time.Time {
		t.Helper()
		d, err := time.ParseInLocation(time.DateOnly, s, loc)
		require.NoError(t, err)
		return d
	}
	var calls []rollupInput
	open := func() (*Worker, *single.Store) {
		t.Helper()
		store, err := single.Open(ctx, path)
		require.NoError(t, err)
		w, err := Open(work, "", func(_ context.Context, _ string, input string) (string, error) {
			var got rollupInput
			require.NoError(t, json.Unmarshal([]byte(input), &got))
			calls = append(calls, got)
			return noChange, nil
		}, zap.NewNop())
		require.NoError(t, err)
		return w, store
	}

	// Reopen the prepared database before first activation.
	w, store := open()
	require.NoError(t, w.Close())
	require.NoError(t, store.Close())
	w, store = open()
	require.NoError(t, w.activateWorkspaceRollups(ctx, store, zone, time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC), noPendingDaily))
	require.Equal(t, day("2026-12-02"), w.firstDay)
	require.Equal(t, day("2026-11-30"), w.firstWeek)
	for name, contents := range map[string]string{
		"2026-12-01.md":  "pre-boundary day",
		"2026-12-02.md":  "morning\n\nevening\n",
		"2026-12-03.md":  "already rolled up",
		"2026-11-w48.md": "pre-boundary week",
		"2026-11-w49.md": "full weekly notes\n" + markerLine("week 2026-12-03.md") + "\nlater notes\n",
	} {
		require.NoError(t, w.files.WriteFile(name, []byte(contents), 0600))
	}
	w.rollups(ctx, day("2026-12-02"))
	require.Empty(t, calls)
	w.rollups(ctx, day("2026-12-04"))
	require.Len(t, calls, 1)
	require.Equal(t, "2026-12-02.md", calls[0].Source)
	require.Equal(t, "morning\n\nevening\n", calls[0].NewNotes)
	weekly := calls[0].Existing
	require.NoError(t, w.Close())
	require.NoError(t, store.Close())

	w, store = open()
	defer w.Close()
	defer store.Close()
	require.NoError(t, w.activateWorkspaceRollups(ctx, store, "UTC", day("2026-12-10"), noPendingDaily))
	require.Equal(t, day("2026-12-02"), w.firstDay)
	require.Equal(t, day("2026-11-30"), w.firstWeek)
	require.Equal(t, "no_change", rollupResult(t, store, "week", "2026-12-02.md"))
	require.Equal(t, "appended", rollupResult(t, store, "week", "2026-12-03.md"))
	require.Empty(t, rollupResult(t, store, "week", "2026-12-01.md"))
	w.rollups(ctx, day("2026-12-06"))
	require.Len(t, calls, 1)
	w.rollups(ctx, day("2026-12-07"))
	w.rollups(ctx, day("2026-12-08"))
	require.Len(t, calls, 2)
	require.Equal(t, "2026-11-w49.md", calls[1].Source)
	require.Equal(t, "2026-11.md", calls[1].Target)
	require.Equal(t, weekly, calls[1].NewNotes)
	b, err := w.files.ReadFile("2026-11-w49.md")
	require.NoError(t, err)
	require.Equal(t, weekly, string(b))
	require.Equal(t, "no_change", rollupResult(t, store, "month", "2026-11-w49.md"))
}

func TestFailedDailyRollupHoldsClosedWeek(t *testing.T) {
	var calls []string
	fail := true
	w, err := Open(t.TempDir(), "", func(_ context.Context, kind, _ string) (string, error) {
		calls = append(calls, kind)
		if kind == "week" && fail {
			return "", context.DeadlineExceeded
		}
		return noChange, nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	store := activateTestRollups(t, w, "2026-12-02")
	require.NoError(t, w.files.WriteFile("2026-12-06.md", []byte("Sunday notes"), 0600))
	require.NoError(t, w.files.WriteFile("2026-11-w49.md", []byte("Weekly notes"), 0600))
	today := time.Date(2026, 12, 7, 0, 0, 0, 0, w.loc)
	w.rollups(t.Context(), today)
	require.Equal(t, []string{"week"}, calls)
	require.Empty(t, rollupResult(t, store, "month", "2026-11-w49.md"))
	fail = false
	w.rollups(t.Context(), today)
	require.Equal(t, []string{"week", "week", "month"}, calls)
}

func TestWorkspaceRollupRecoversMarkerPastRequestBudget(t *testing.T) {
	w, err := Open(t.TempDir(), "", nil, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	store := activateTestRollups(t, w, "2026-12-02")
	const source, target = "2026-12-03.md", "2026-11-w49.md"
	longBody := strings.Repeat("x", requestBudget+1) + "\n"
	require.NoError(t, w.files.WriteFile(target, []byte(longBody), 0600))
	require.ErrorIs(t, w.workspaceRollup(t.Context(), "week", source, target), errTooLarge)
	require.Empty(t, rollupResult(t, store, "week", source))

	body := longBody + markerLine("week "+source) + "\r\nlater notes\n"
	require.NoError(t, w.files.WriteFile(target, []byte(body), 0600))
	require.NoError(t, w.workspaceRollup(t.Context(), "week", source, target))
	require.Equal(t, "appended", rollupResult(t, store, "week", source))
	preserved, err := w.files.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, body, string(preserved))
}
