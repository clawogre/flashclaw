package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/storage/sqlite/single"
)

func activateTestRollups(t *testing.T, w *Worker, firstDay string) *single.Store {
	t.Helper()
	store, err := single.Open(t.Context(), filepath.Join(t.TempDir(), single.Filename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	day, err := time.Parse(time.DateOnly, firstDay)
	require.NoError(t, err)
	require.NoError(t, w.activateWorkspaceRollups(t.Context(), store, "UTC", day, noPendingDaily))
	return store
}

func noPendingDaily(context.Context) ([]string, error) { return nil, nil }

func rollupResult(t *testing.T, store *single.Store, kind, source string) string {
	t.Helper()
	ledgerKind := "day_to_week"
	day, valid := dayFromName(source, time.UTC)
	if kind == "month" {
		ledgerKind = "week_to_month"
		day, valid = weekFromName(source, time.UTC)
	}
	require.True(t, valid)
	outcome, err := store.RollupResult(t.Context(), ledgerKind, day.Format(time.DateOnly))
	require.NoError(t, err)
	return outcome
}

func TestRollupsCloseSundayBeforeCrossMonthWeek(t *testing.T) {
	dir := t.TempDir()
	var sequence []string
	w, err := Open(dir, "", func(_ context.Context, kind, input string) (string, error) {
		var got rollupInput
		if err := json.Unmarshal([]byte(input), &got); err != nil {
			t.Fatal(err)
		}
		sequence = append(sequence, kind+":"+got.Source+":"+got.Target)
		if kind == "month" && !strings.Contains(got.NewNotes, "Sunday rollup") {
			t.Fatal("month used incomplete week")
		}
		return "Sunday rollup", nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	activateTestRollups(t, w, "2026-11-30")
	put := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "memory", name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put("2026-12-06.md", "Sunday daily input")
	put("2026-11-w49.md", "Prior weekly text\n")
	put("2026-11.md", "Prior monthly text\n")
	today := time.Date(2026, 12, 7, 0, 0, 0, 0, w.loc)
	w.rollups(t.Context(), today)
	w.rollups(t.Context(), today)
	want := []string{"week:2026-12-06.md:2026-11-w49.md", "month:2026-11-w49.md:2026-11.md"}
	require.Equal(t, want, sequence, "rollup sequence %v", sequence)
	b, err := os.ReadFile(filepath.Join(dir, "memory", "2026-11.md"))
	if err != nil || !strings.HasPrefix(string(b), "Prior monthly text\n") || strings.Count(string(b), "Sunday rollup") != 1 {
		t.Fatalf("monthly content %q, %v", b, err)
	}
	if got := weekName(time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local)); got != "2026-12-w53.md" {
		t.Fatalf("year boundary week: %v", got)
	}
}

func TestContextSnapshotIncludesOnlyCurrentPeriodsAndLongTerm(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, "", nil, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	for file, text := range map[string]string{"MEMORY.md": "stable preference", "2026-12-02.md": "day", "2026-11-w49.md": "week", "2026-12.md": "month", "2026-12-01.md": "old day"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "memory", file), []byte(text), 0600))
	}
	first := readContext(t.Context(), w.longTerm, w.files, day, zap.NewNop())
	if strings.Contains(first, "old day") || !strings.Contains(first, "stable preference") || !strings.Contains(first, "2026-11-w49.md") || !strings.Contains(first, "2026-12.md") || !strings.Contains(first, "2026-12-02.md") {
		t.Fatalf("snapshot: %s", first)
	}
	require.NoError(t, publishWorkspaceBlock(w.files, "2026-12-02.md", workspaceDailyMarker(1, 1), "day", "clarification"))
	second := readContext(t.Context(), w.longTerm, w.files, day, zap.NewNop())
	var notes []note
	require.NoError(t, json.Unmarshal([]byte(second), &notes))
	if len(notes) != 4 || notes[1] != (note{"2026-12-02.md", "day\n\nclarification\n" + markerLine(workspaceDailyMarker(1, 1)) + "\n"}) {
		t.Fatalf("updated snapshot: %s", second)
	}
}

func TestSplitMemoryDirectories(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	w, err := Open(work, data, nil, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	day := time.Now().Format(time.DateOnly) + ".md"
	for path, body := range map[string]string{
		filepath.Join(work, "memory", "MEMORY.md"): "long term note",
		filepath.Join(work, "memory", day):         "wrong period directory",
		filepath.Join(data, "memory", "MEMORY.md"): "wrong long term directory",
	} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	}
	require.NoError(t, publishWorkspaceBlock(w.files, day, workspaceDailyMarker(1, 1), "", "private period note"))
	for _, got := range []string{w.Context(t.Context()), ReadContext(t.Context(), work, data, zap.NewNop())} {
		require.Contains(t, got, "long term note")
		require.Contains(t, got, "private period note")
		require.NotContains(t, got, "wrong period directory")
		require.NotContains(t, got, "wrong long term directory")
	}
	require.NoDirExists(t, filepath.Join(work, "data"))
	require.NoDirExists(t, filepath.Join(data, "queue"))
}

func TestMemoryRequestTokenCounterAndFallback(t *testing.T) {
	body, err := json.Marshal("お誕生日おめでとう")
	require.NoError(t, err)

	w := &Worker{}
	require.EqualValues(t, 10, w.requestTokens(body))

	w.countText = func(string) (int64, bool) { return 0, false }
	// Memory's existing fallback charges one token per non-ASCII rune.
	require.EqualValues(t, 3, w.requestTokens([]byte(`"雪😀"`)))
}

func TestRequestChecksFinalJSONAndByteCap(t *testing.T) {
	w := &Worker{
		countText: func(input string) (int64, bool) {
			if len(input) > requestBudget {
				t.Fatal("byte cap must run before counting")
			}
			return requestTokenBudget + 1, true
		},
		summarize: func(context.Context, string, string) (string, error) {
			t.Fatal("oversized request reached the summarizer")
			return "", nil
		},
	}
	for _, kind := range []string{"week", "month"} {
		t.Run(kind, func(t *testing.T) {
			for _, payload := range []string{"fits bytes", strings.Repeat("a", requestBudget)} {
				if _, err := w.request(t.Context(), kind, payload); !errors.Is(err, errTooLarge) {
					t.Fatalf("request with %d payload bytes: %v", len(payload), err)
				}
			}
		})
	}
}
