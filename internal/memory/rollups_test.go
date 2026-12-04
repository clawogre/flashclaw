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

	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
)

func TestRollupActivationAndProgressSurviveSQLiteReopen(t *testing.T) {
	ctx := t.Context()
	work := t.TempDir()
	path := filepath.Join(work, "db", "history.sqlite3")
	loc := time.FixedZone("service", 8*60*60)
	day := func(s string) time.Time {
		t.Helper()
		d, err := time.ParseInLocation(time.DateOnly, s, loc)
		require.NoError(t, err)
		return d
	}
	var calls []rollupInput
	open := func() (*Worker, *sqlite.Store) {
		t.Helper()
		store, err := sqlite.Open(ctx, path)
		require.NoError(t, err)
		w, err := Open(work, "", nil, nil, func(_ context.Context, _ string, input string) (string, error) {
			var got rollupInput
			require.NoError(t, json.Unmarshal([]byte(input), &got))
			calls = append(calls, got)
			return noChange, nil
		}, zap.NewNop())
		require.NoError(t, err)
		w.loc = loc
		return w, store
	}

	// Create and reopen the database before first activation, as with an upgrade.
	w, store := open()
	require.NoError(t, w.Close())
	require.NoError(t, store.Close())
	w, store = open()
	require.NoError(t, w.ActivateRollups(ctx, store, time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)))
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
	require.NoError(t, w.ActivateRollups(ctx, store, day("2026-12-10")))
	require.Equal(t, day("2026-12-02"), w.firstDay)
	require.Equal(t, day("2026-11-30"), w.firstWeek)
	for _, source := range []string{"2026-12-02.md", "2026-12-03.md"} {
		done, err := store.MemoryRollupDone(ctx, "week", source)
		require.NoError(t, err)
		require.True(t, done)
	}
	done, err := store.MemoryRollupDone(ctx, "week", "2026-12-01.md")
	require.NoError(t, err)
	require.False(t, done)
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
	done, err = store.MemoryRollupDone(ctx, "month", "2026-11-w49.md")
	require.NoError(t, err)
	require.True(t, done)
}

func TestFailedDailyRollupHoldsClosedWeek(t *testing.T) {
	var calls []string
	fail := true
	w, err := Open(t.TempDir(), "", nil, nil, func(_ context.Context, kind, _ string) (string, error) {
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
	done, err := store.MemoryRollupDone(t.Context(), "month", "2026-11-w49.md")
	require.NoError(t, err)
	require.False(t, done)
	fail = false
	w.rollups(t.Context(), today)
	require.Equal(t, []string{"week", "week", "month"}, calls)
}

func TestReadRollupTargetRecoversMarkerPastRequestBudget(t *testing.T) {
	w, err := Open(t.TempDir(), "", nil, nil, nil, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	const target, marker = "2026-11-w49.md", "week 2026-12-03.md"
	longLine := strings.Repeat("x", requestBudget) + markerLine(marker) + "\n"
	require.NoError(t, w.files.WriteFile(target, []byte(longLine), 0600))
	_, committed, err := w.readRollupTarget(target, marker)
	require.ErrorIs(t, err, errTooLarge)
	require.False(t, committed)

	body := longLine + markerLine(marker) + "\r\nlater notes\n"
	require.NoError(t, w.files.WriteFile(target, []byte(body), 0600))
	existing, committed, err := w.readRollupTarget(target, marker)
	require.NoError(t, err)
	require.True(t, committed)
	require.Empty(t, existing)
}
