package memory

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/vision"
)

type fakeEpochSource struct {
	e     conversation.Epoch
	rows  []conversation.StoredTurn
	reads int
}

func (f *fakeEpochSource) Epoch(_ context.Context, _ int64) (conversation.Epoch, error) {
	return f.e, nil
}

func (f *fakeEpochSource) EpochTurns(_ context.Context, e conversation.Epoch, after int64, limit int) ([]conversation.StoredTurn, error) {
	f.reads++
	var rows []conversation.StoredTurn
	for _, r := range f.rows {
		if r.ID > after && r.ID <= e.CurrentVersion {
			rows = append(rows, r)
		}
		if len(rows) == limit {
			break
		}
	}
	return rows, nil
}

func TestExtractUsesCoherentVersionAndDeduplicates(t *testing.T) {
	dir := t.TempDir()
	src := &fakeEpochSource{e: conversation.Epoch{ID: 17, OwnedAfterID: 2, CurrentVersion: 5, MemoryVersion: 3}, rows: []conversation.StoredTurn{
		{ID: 2, User: "inherited"},
		{ID: 3, User: "already processed"},
		{ID: 5, User: "new unfinished decision", MemoryReplyTarget: "option text"},
	}}
	n := 0
	w, err := Open(dir, "", src, func(_ context.Context, id, v int64) error {
		if id != 17 || v != 5 {
			t.Fatalf("advance used current instead of captured version: %d/%d", id, v)
		}
		src.e.MemoryVersion = v
		return nil
	}, func(_ context.Context, kind, input string) (string, error) {
		n++
		var got dailyInput
		if err := json.Unmarshal([]byte(input), &got); err != nil {
			t.Fatal(err)
		}
		if kind != "day" || len(got.Turns) != 3 || got.Turns[0].New || got.Turns[1].New || !got.Turns[2].New || !got.Turns[2].Unfinished || got.Turns[2].ReplyTarget != "option text" {
			t.Fatalf("incorrect eligibility: %+v", got)
		}
		src.e.CurrentVersion = 8
		return "- New decision", nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	require.NoError(t, w.extract(t.Context(), 17, day))
	if src.e.MemoryVersion != 5 {
		t.Fatal("captured version not saved")
	}
	src.e.CurrentVersion = 5
	require.NoError(t, w.extract(t.Context(), 17, day))
	if n != 1 || src.reads != 1 {
		t.Fatalf("duplicate reprocessed: calls=%d reads=%d", n, src.reads)
	}
	b, err := os.ReadFile(filepath.Join(dir, "memory", "2026-12-01.md"))
	if err != nil || !strings.Contains(string(b), "- New decision") {
		t.Fatalf("missing append: %s, %v", b, err)
	}
}

func activateTestRollups(t *testing.T, w *Worker, firstDay string) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "db", "history.sqlite3"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	day, err := time.ParseInLocation(time.DateOnly, firstDay, w.loc)
	require.NoError(t, err)
	require.NoError(t, w.ActivateRollups(t.Context(), store, day))
	return store
}

func TestRollupsCloseSundayBeforeCrossMonthWeek(t *testing.T) {
	dir := t.TempDir()
	var sequence []string
	w, err := Open(dir, "", nil, nil, func(_ context.Context, kind, input string) (string, error) {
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
	today := time.Date(2026, 12, 7, 0, 0, 0, 0, time.Local)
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

func TestDiskQueueOnlyPersistsEpochID(t *testing.T) {
	dir := t.TempDir()
	source := &fakeEpochSource{}
	w, err := Open(dir, "", source, nil, nil, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, w.queue.Put([]byte{9, 0, 0, 0, 0, 0, 0, 0}))
	require.NoError(t, w.queue.PutBack([]byte{8, 0, 0, 0, 0, 0, 0, 0}))
	require.NoError(t, w.Close())
	w, err = Open(dir, "", source, nil, nil, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	require.EqualValues(t, 2, w.queue.Depth())
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := w.queue.Take(ctx)
	require.NoError(t, err)
	require.Equal(t, []byte{8, 0, 0, 0, 0, 0, 0, 0}, got)
	w.drain(t.Context())
	if w.queue.Depth() != 0 {
		t.Fatalf("queue was not consumed")
	}
}

func TestContextSnapshotIncludesOnlyCurrentPeriodsAndLongTerm(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, "", nil, nil, nil, zap.NewNop())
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
	require.NoError(t, appendBlock(w.files, "2026-12-02.md", "epoch 1 1", "clarification"))
	second := readContext(t.Context(), w.longTerm, w.files, day, zap.NewNop())
	var notes []note
	require.NoError(t, json.Unmarshal([]byte(second), &notes))
	if len(notes) != 4 || notes[1] != (note{"2026-12-02.md", "day\n\nclarification\n" + markerLine("epoch 1 1") + "\n"}) {
		t.Fatalf("updated snapshot: %s", second)
	}
}

func TestSplitMemoryAndQueue(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	legacy := filepath.Join(data, "queue", "memory")
	require.NoError(t, os.MkdirAll(filepath.Join(legacy, "queue"), 0700))
	oldNames := []string{"worker.lock", "daily-epoch-1.pending", "week-2026-12-04.md.done", "queue/epochs.diskqueue.meta.dat"}
	for _, name := range oldNames {
		require.NoError(t, os.WriteFile(filepath.Join(legacy, name), []byte(name), 0600))
	}
	w, err := Open(work, data, nil, nil, nil, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	day := time.Now().Format(time.DateOnly) + ".md"
	for path, body := range map[string]string{
		filepath.Join(work, "memory", "MEMORY.md"): "long term note",
		filepath.Join(work, "memory", day):         "old layout note",
		filepath.Join(data, "memory", "MEMORY.md"): "not long term",
	} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
	}
	require.NoError(t, appendBlock(w.files, day, "epoch 1 1", "private period note"))
	require.NoError(t, w.queue.Put([]byte{1, 0, 0, 0, 0, 0, 0, 0}))
	for _, got := range []string{w.Context(t.Context()), ReadContext(t.Context(), work, data, zap.NewNop())} {
		if !strings.Contains(got, "long term note") || !strings.Contains(got, "private period note") || strings.Contains(got, "old layout note") || strings.Contains(got, "not long term") {
			t.Fatalf("unexpected split memory snapshot: %s", got)
		}
	}
	require.NoError(t, w.queue.PutBack([]byte{2, 0, 0, 0, 0, 0, 0, 0}))
	require.NoError(t, w.queue.Close())
	for _, name := range []string{"memory-epochs", "memory-epochs-retry"} {
		require.FileExists(t, filepath.Join(data, "queue", "memory-epochs", name+".diskqueue.meta.dat"))
	}
	require.NoDirExists(t, filepath.Join(data, "queue", "memory-epochs-retry"))
	for _, name := range oldNames {
		got, err := os.ReadFile(filepath.Join(legacy, name))
		require.NoError(t, err)
		require.Equal(t, name, string(got))
	}
	if _, err := os.Stat(filepath.Join(work, "data")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("split worker created state inside workspace: %v", err)
	}
}

func TestDailyExtractionWithTypedImageAttachments(t *testing.T) {
	first := strings.Repeat("a", 40) + ".png"
	second := strings.Repeat("b", 40) + ".jpg"
	literal := "image://" + strings.Repeat("c", 40) + ".png"
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name            string
		response        error
		invalid         bool
		oversizedOutput bool
	}{
		{name: "success"},
		{name: "invalid reference", invalid: true},
		{name: "image read failed", response: vision.ErrImageNotFound},
		{name: "upstream input limit", response: conversation.ErrCompactionInputTooLarge},
		{name: "send failed", response: errors.New("offline send failure")},
		{name: "oversized output", oversizedOutput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			src := &fakeEpochSource{
				e: conversation.Epoch{ID: 7, OwnedAfterID: 1, MemoryVersion: 1, CurrentVersion: pageSize + 1, Summary: literal},
				rows: []conversation.StoredTurn{
					{ID: 1, ImageIDs: []string{second}, User: strings.Repeat("雪", requestBudget/3+1), Assistant: "old context"},
					{ID: 2, User: literal},
					{ID: 3, ImageIDs: []string{first, second}, User: "New caption"},
				},
			}
			for id := int64(4); id <= pageSize; id++ {
				src.rows = append(src.rows, conversation.StoredTurn{ID: id})
			}
			src.rows = append(src.rows, conversation.StoredTurn{ID: pageSize + 1, ImageIDs: []string{second}})
			if tc.invalid {
				src.rows[2].ImageIDs = []string{"invalid"}
			}
			addition := "- Keep the reference image://" + first
			advances, calls := 0, 0
			w, err := Open(dir, "", src, func(_ context.Context, id, version int64) error {
				if id != src.e.ID || version != src.e.CurrentVersion {
					t.Fatalf("wrong watermark: %d/%d", id, version)
				}
				advances++
				src.e.MemoryVersion = version
				return nil
			}, func(context.Context, string, string) (string, error) {
				t.Fatal("a typed attachment was downgraded to text")
				return "", nil
			}, zap.NewNop(), WithDailyImageSummarizer(func(_ context.Context, input string, ids []string) (string, error) {
				calls++
				var got dailyInput
				if err := json.Unmarshal([]byte(input), &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(ids, []string{second, first, second, second}) || got.ExistingDaily != literal || got.PreviousSummary != literal ||
					len(got.Turns) != len(src.rows) || got.Turns[0].User != src.rows[0].User || got.Turns[0].New || !reflect.DeepEqual(got.Turns[0].ImageIDs, []string{second}) || len(got.Turns[1].ImageIDs) != 0 ||
					!got.Turns[2].New || !reflect.DeepEqual(got.Turns[2].ImageIDs, []string{first, second}) || !reflect.DeepEqual(got.Turns[pageSize].ImageIDs, []string{second}) {
					t.Fatalf("wrong daily attachment provenance: %d turns, %v", len(got.Turns), ids)
				}
				if tc.oversizedOutput {
					return strings.Repeat("x", outputBudget+1), nil
				}
				return addition, tc.response
			}))
			require.NoError(t, err)
			defer w.Close()
			path := filepath.Join(dir, "memory", day.Format(time.DateOnly)+".md")
			require.NoError(t, os.WriteFile(path, []byte(literal), 0600))
			err = w.extract(ctx, src.e.ID, day)
			wantCalls := 1
			if tc.invalid {
				wantCalls = 0
			}
			if !tc.invalid && src.reads != 2 {
				t.Fatalf("read %d pages, want 2", src.reads)
			}
			require.Equal(t, wantCalls, calls, "got %d summary calls, want %d", calls, wantCalls)
			content, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			if tc.invalid || tc.response != nil || tc.oversizedOutput {
				if err == nil || string(content) != literal || advances != 0 || src.e.MemoryVersion != 1 {
					t.Fatalf("failure changed daily or watermark: %v, %d", err, advances)
				}
				return
			}
			if err != nil || advances != 1 || src.e.MemoryVersion != pageSize+1 || !strings.Contains(string(content), addition) {
				t.Fatalf("daily extraction did not save reference and advance: %v, %d", err, advances)
			}
		})
	}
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

func TestSharedWorkerKeepsTelegramBacklogAcrossFeishuOnlyRun(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	telegram := &fakeEpochSource{
		e:    conversation.Epoch{ID: 1, CurrentVersion: 1},
		rows: []conversation.StoredTurn{{ID: 1, User: "telegram-only source fixture"}},
	}
	feishu := &fakeEpochSource{
		e:    conversation.Epoch{ID: 1, CurrentVersion: 1},
		rows: []conversation.StoredTurn{{ID: 1, User: "feishu-only source fixture"}},
	}
	var collected []string
	summary := func(_ context.Context, kind, input string) (string, error) {
		require.Equal(t, "day", kind)
		var data dailyInput
		require.NoError(t, json.Unmarshal([]byte(input), &data))
		require.Len(t, data.Turns, 1)
		collected = append(collected, data.Turns[0].User)
		return noChange, nil
	}
	advance := func(source *fakeEpochSource) func(context.Context, int64, int64) error {
		return func(_ context.Context, _, v int64) error {
			source.e.MemoryVersion = v
			return nil
		}
	}
	pending := WithAdditionalEpochs(func(_ context.Context, _ int) iter.Seq[EpochJob] {
		return func(yield func(EpochJob) bool) {
			if feishu.e.MemoryVersion < feishu.e.CurrentVersion {
				yield(EpochJob{SourceID: strings.Repeat("a", 64), ID: 1, Source: feishu, Advance: advance(feishu)})
			}
		}
	})

	legacy, err := Open(dir, "", telegram, advance(telegram), summary, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, legacy.queue.Put(binary.LittleEndian.AppendUint64(nil, 1)))
	require.NoError(t, legacy.Close())

	feishuOnly, err := Open(dir, "", nil, nil, summary, zap.NewNop(), WithoutTelegramQueue(), pending)
	require.NoError(t, err)
	feishuOnly.drain(ctx)
	require.NoError(t, feishuOnly.Close())
	require.Equal(t, []string{"feishu-only source fixture"}, collected)
	require.Zero(t, telegram.e.MemoryVersion)
	require.EqualValues(t, 1, feishu.e.MemoryVersion)

	feishu.e.CurrentVersion = 2
	feishu.rows = []conversation.StoredTurn{{ID: 2, User: "second Feishu fixture"}}
	both, err := Open(dir, "", telegram, advance(telegram), summary, zap.NewNop(), pending)
	require.NoError(t, err)
	defer both.Close()
	both.drain(ctx)
	require.Equal(t, []string{"feishu-only source fixture", "telegram-only source fixture", "second Feishu fixture"}, collected)
	require.EqualValues(t, 1, telegram.e.MemoryVersion)
	require.EqualValues(t, 2, feishu.e.MemoryVersion)
}
