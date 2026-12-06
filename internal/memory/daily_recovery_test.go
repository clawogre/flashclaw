package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

func hasBlock(text, marker string) bool {
	return strings.Contains("\n"+text+"\n", "\n"+markerLine(marker)+"\n")
}

func TestExtractRecoversDailyWatermark(t *testing.T) {
	for _, tc := range []struct {
		name       string
		days       int
		reopen     bool
		newVersion bool
	}{
		{name: "same day"},
		{name: "next day", days: 1},
		{name: "next day after restart", days: 1, reopen: true},
		{name: "later version after restart", days: 9, reopen: true, newVersion: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			day := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
			src := &fakeEpochSource{e: conversation.Epoch{ID: 17, CurrentVersion: 1}, rows: []conversation.StoredTurn{
				{ID: 1, User: "first decision"},
			}}
			var attempts []int64
			var requested [][]int64
			open := func() *Worker {
				t.Helper()
				w, err := Open(dir, "", src, func(_ context.Context, id, version int64) error {
					if id != 17 || version <= src.e.MemoryVersion {
						t.Fatalf("invalid watermark attempt: %d/%d", id, version)
					}
					attempts = append(attempts, version)
					if len(attempts) == 1 {
						return errors.New("injected write failure")
					}
					src.e.MemoryVersion = version
					return nil
				}, func(_ context.Context, _ string, input string) (string, error) {
					var got dailyInput
					if err := json.Unmarshal([]byte(input), &got); err != nil {
						t.Fatal(err)
					}
					var ids []int64
					for _, turn := range got.Turns {
						if turn.New {
							ids = append(ids, turn.ID)
						}
					}
					requested = append(requested, ids)
					return "- Daily addition", nil
				}, zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				return w
			}
			w := open()
			defer func() { _ = w.Close() }()
			// A marker-shaped suffix of a long line is still part of that line.
			notes := strings.Repeat("x", requestBudget) + markerLine("epoch 17 3") + "\n"
			require.NoError(t, w.files.WriteFile(day.Format(time.DateOnly)+".md", []byte(notes), 0600))
			if err := w.extract(t.Context(), 17, day); err == nil || err.Error() != "advance_version" {
				t.Fatalf("wanted injected watermark error, got %v", err)
			}
			if tc.newVersion {
				require.NoError(t, appendBlock(w.files, day.Format(time.DateOnly)+".md", "epoch 17 2", "Second commit"))
				require.NoError(t, appendBlock(w.files, day.Format(time.DateOnly)+".md", "epoch 23 7", "Interleaved notes"))
				require.NoError(t, appendBlock(w.files, day.Format(time.DateOnly)+".md", "epoch 17 1", "Lower version later in file"))
				require.NoError(t, appendBlock(w.files, day.Format(time.DateOnly)+".md", "epoch 17 99", "Out-of-range notes"))
			}
			oldPath := filepath.Join(dir, "memory", day.Format(time.DateOnly)+".md")
			before, err := os.ReadFile(oldPath)
			if err != nil || !hasBlock(string(before), "epoch 17 1") || src.e.MemoryVersion != 0 {
				t.Fatalf("failure did not leave written marker and old watermark: %q, %v, %d", before, err, src.e.MemoryVersion)
			}
			if tc.reopen {
				require.NoError(t, w.Close())
				w = open()
			}
			wantAttempts, wantRequests := []int64{1, 1}, [][]int64{{1}}
			if tc.newVersion {
				src.e.CurrentVersion = 3
				src.rows = append(src.rows, conversation.StoredTurn{ID: 2, User: "second decision"},
					conversation.StoredTurn{ID: 3, User: "third decision"})
				wantAttempts = []int64{1, 2, 3}
				wantRequests = append(wantRequests, []int64{3})
			}
			retryDay := day.AddDate(0, 0, tc.days)
			require.NoError(t, w.extract(t.Context(), 17, retryDay))
			if !reflect.DeepEqual(attempts, wantAttempts) || !reflect.DeepEqual(requested, wantRequests) || src.e.MemoryVersion != src.e.CurrentVersion || src.reads != len(wantRequests) {
				t.Fatalf("attempts=%v, requested=%v, watermark=%d, history reads=%d", attempts, requested, src.e.MemoryVersion, src.reads)
			}
			after, err := os.ReadFile(oldPath)
			if string(before) != string(after) || err != nil {
				t.Fatalf("old daily changed: %q, %v", after, err)
			}
			if tc.days != 0 {
				b, err := os.ReadFile(filepath.Join(dir, "memory", retryDay.Format(time.DateOnly)+".md"))
				switch {
				case tc.newVersion:
					if err != nil || !hasBlock(string(b), "epoch 17 3") || hasBlock(string(b), "epoch 17 1") || strings.Count(string(b), "- Daily addition") != 1 {
						t.Fatalf("invalid new daily: %q, %v", b, err)
					}
				case !errors.Is(err, os.ErrNotExist):
					t.Fatalf("unexpected new daily: %q, %v", b, err)
				}
			}
		})
	}
}

func TestPendingDailyWithoutCommitMarkerDoesNotAdvance(t *testing.T) {
	for _, previous := range []string{"", "partial append\n<!-- flashclaw-memory: epoch 17 1", "partial multibyte tail: \xe4\xb8", markerLine("epoch 17 10")} {
		dir := t.TempDir()
		src := &fakeEpochSource{e: conversation.Epoch{ID: 17, CurrentVersion: 1}, rows: []conversation.StoredTurn{{ID: 1}}}
		requested := false
		w, err := Open(dir, "", src, func(_ context.Context, _, version int64) error {
			if !requested {
				t.Fatal("advanced without a complete exact commit marker or a successful summary")
			}
			src.e.MemoryVersion = version
			return nil
		}, func(context.Context, string, string) (string, error) {
			requested = true
			return "- Recovered addition", nil
		}, zap.NewNop())
		require.NoError(t, err)
		defer w.Close()
		const oldName = "2026-12-31.md"
		if previous != "" {
			require.NoError(t, w.files.WriteFile(oldName, []byte(previous), 0600))
		}
		require.NoError(t, w.extract(t.Context(), 17, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
		b, err := w.files.ReadFile("2027-01-01.md")
		if src.e.MemoryVersion != 1 || err != nil || !hasBlock(string(b), "epoch 17 1") {
			t.Fatalf("did not recover: watermark=%d, daily=%q, err=%v", src.e.MemoryVersion, b, err)
		}
	}
}

type observedDailyWrites struct {
	strings.Builder
	onSync func(string) error
}

func (f *observedDailyWrites) Sync() error { return f.onSync(f.String()) }

func TestDailyMarkerIsWrittenOnlyAfterPayloadSync(t *testing.T) {
	injected := errors.New("sync failed")
	for _, failPayload := range []bool{true, false} {
		calls := 0
		const marker = "epoch 17 1"
		f := &observedDailyWrites{onSync: func(text string) error {
			calls++
			switch calls {
			case 1:
				if text != "\n\n- New fact\n" {
					t.Fatalf("payload sync received %q", text)
				}
				if failPayload {
					return injected
				}
			case 2:
				if !hasBlock(text, marker) {
					t.Fatalf("final sync missing marker: %q", text)
				}
				return injected
			default:
				t.Fatal("unexpected additional sync")
			}
			return nil
		}}
		if err := writeMemoryBlock(f, marker, "- New fact"); !errors.Is(err, injected) || hasBlock(f.String(), marker) == failPayload {
			t.Fatalf("failed payload=%t, unexpected state: text=%q, err=%v", failPayload, f.String(), err)
		}
	}
}

func TestExtractIgnoresMarkerInOlderDaily(t *testing.T) {
	src := &fakeEpochSource{e: conversation.Epoch{ID: 17, CurrentVersion: 1}, rows: []conversation.StoredTurn{{ID: 1}}}
	calls := 0
	w, err := Open(t.TempDir(), "", src, func(_ context.Context, _, version int64) error {
		src.e.MemoryVersion = version
		return nil
	}, func(_ context.Context, _ string, input string) (string, error) {
		calls++
		var got dailyInput
		require.NoError(t, json.Unmarshal([]byte(input), &got))
		require.Contains(t, got.ExistingDaily, "Older commit")
		require.True(t, got.Turns[0].New)
		return "Extracted again", nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	require.NoError(t, appendBlock(w.files, "2026-12-01.md", "epoch 17 1", "Older commit"))
	require.NoError(t, appendBlock(w.files, "2026-12-02.md", "epoch 23 1", "Newest daily"))
	require.NoError(t, w.files.Mkdir("2026-12-03.md", 0700))
	// Processing into the older date still uses its notes for the prompt, but
	// deliberately ignores its marker when deciding whether to extract.
	require.NoError(t, w.extract(t.Context(), 17, time.Date(2026, 12, 1, 0, 0, 0, 0, w.loc)))
	require.Equal(t, 1, calls)
	b, err := w.files.ReadFile("2026-12-01.md")
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(b), markerLine("epoch 17 1")))
}

func TestDailyRecoveryIgnoresOldFeishuReceiptAndOtherEpochs(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	name := day.Format(time.DateOnly) + ".md"
	var inputs []string
	w, err := Open(dir, "", nil, nil, func(_ context.Context, _ string, input string) (string, error) {
		inputs = append(inputs, input)
		return "- synthetic addition", nil
	}, zap.NewNop(), WithoutTelegramQueue())
	require.NoError(t, err)
	defer w.Close()

	legacy := "feishu-epoch-v1 main-" + strings.Repeat("a", 64) + " 1 1"
	require.NoError(t, appendBlock(w.files, name, legacy, "- old Feishu addition"))
	require.NoError(t, appendBlock(w.files, name, "epoch 10 1", "- another epoch"))
	src := &fakeEpochSource{
		e:    conversation.Epoch{ID: 1, CurrentVersion: 1},
		rows: []conversation.StoredTurn{{ID: 1, User: "synthetic raw turn"}},
	}
	job := EpochJob{Feishu: true, ID: 1, Source: src,
		DailyCommit: func(context.Context, int64) (string, error) { return day.Format(time.DateOnly), nil },
		Advance: func(_ context.Context, id, v int64) error {
			require.EqualValues(t, 1, id)
			src.e.MemoryVersion = v
			return nil
		},
	}
	require.NoError(t, w.extractJob(t.Context(), job, day))
	require.EqualValues(t, 1, src.e.MemoryVersion)
	require.Len(t, inputs, 1)
	require.Contains(t, inputs[0], "synthetic raw turn")
	daily, err := os.ReadFile(filepath.Join(dir, "memory", name))
	require.NoError(t, err)
	require.True(t, hasBlock(string(daily), legacy))
	require.True(t, hasBlock(string(daily), "epoch 1 1"))
	require.NoError(t, w.extractJob(t.Context(), job, day))
	require.Len(t, inputs, 1)
}

func TestFeishuDailyCommitRecoversAfterNewerDailyAndRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	src := &fakeEpochSource{
		e:    conversation.Epoch{ID: 1, CurrentVersion: 1},
		rows: []conversation.StoredTurn{{ID: 1, User: "first fixture"}},
	}
	var commitDay string
	var requests int
	advanceFails := true
	job := EpochJob{
		Feishu: true, ID: 1, Source: src,
		DailyCommit: func(context.Context, int64) (string, error) { return commitDay, nil },
		RecordDailyCommit: func(_ context.Context, _ int64, date string) error {
			commitDay = date
			return nil
		},
		Advance: func(_ context.Context, _, v int64) error {
			if advanceFails {
				return errors.New("synthetic progress failure")
			}
			src.e.MemoryVersion = v
			commitDay = ""
			return nil
		},
	}
	open := func() *Worker {
		t.Helper()
		w, err := Open(dir, "", nil, nil, func(_ context.Context, _, input string) (string, error) {
			requests++
			if requests == 2 {
				var data dailyInput
				require.NoError(t, json.Unmarshal([]byte(input), &data))
				require.Len(t, data.Turns, 2)
				require.False(t, data.Turns[0].New)
				require.True(t, data.Turns[1].New)
			}
			return "- synthetic addition", nil
		}, zap.NewNop(), WithoutTelegramQueue())
		require.NoError(t, err)
		return w
	}
	first := open()
	require.EqualError(t, first.extractJob(ctx, job, day), "advance_version")
	require.Equal(t, day.Format(time.DateOnly), commitDay)
	old, err := os.ReadFile(filepath.Join(dir, "memory", commitDay+".md"))
	require.NoError(t, err)
	require.True(t, hasBlock(string(old), "epoch 1 1"))
	require.NoError(t, first.Close())

	// Another source has written a more recent day's journal before the retry.
	newDay := day.AddDate(0, 0, 15)
	reopened := open()
	defer reopened.Close()
	require.NoError(t, appendBlock(reopened.files, newDay.Format(time.DateOnly)+".md", dailyMarker(2, 1), "- other source"))
	advanceFails = false
	src.e.CurrentVersion = 2
	src.rows = append(src.rows, conversation.StoredTurn{ID: 2, User: "second fixture"})
	require.NoError(t, reopened.extractJob(ctx, job, newDay))
	require.Equal(t, 2, requests)
	require.EqualValues(t, 2, src.e.MemoryVersion)
	require.Empty(t, commitDay)
	stillOld, err := os.ReadFile(filepath.Join(dir, "memory", day.Format(time.DateOnly)+".md"))
	require.NoError(t, err)
	require.Equal(t, old, stillOld)
	require.NoError(t, reopened.extractJob(ctx, job, newDay))
	require.Equal(t, 2, requests)
}
