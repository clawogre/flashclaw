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

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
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
		{ID: 2, Turn: conversation.Turn{User: "inherited"}},
		{ID: 3, Turn: conversation.Turn{User: "already processed"}},
		{ID: 5, Turn: conversation.Turn{User: "new unfinished decision"}, MemoryReplyTarget: "option text"},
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
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	if err := w.extract(t.Context(), 17, day); err != nil {
		t.Fatal(err)
	}
	if src.e.MemoryVersion != 5 {
		t.Fatal("captured version not saved")
	}
	src.e.CurrentVersion = 5
	if err := w.extract(t.Context(), 17, day); err != nil {
		t.Fatal(err)
	}
	if n != 1 || src.reads != 1 {
		t.Fatalf("duplicate reprocessed: calls=%d reads=%d", n, src.reads)
	}
	b, err := os.ReadFile(filepath.Join(dir, "memory", "2026-12-01.md"))
	if err != nil || !strings.Contains(string(b), "- New decision") {
		t.Fatalf("missing append: %s, %v", b, err)
	}
}

func TestExtractionOverflowDoesNotTruncateOrAdvance(t *testing.T) {
	src := &fakeEpochSource{e: conversation.Epoch{ID: 9, CurrentVersion: 1}, rows: []conversation.StoredTurn{{ID: 1, Turn: conversation.Turn{User: strings.Repeat("句", requestBudget)}}}}
	w, err := Open(t.TempDir(), "", src, func(context.Context, int64, int64) error { t.Fatal("advanced oversized content"); return nil }, func(context.Context, string, string) (string, error) {
		t.Fatal("requested oversized content")
		return "", nil
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.extract(t.Context(), 9, time.Now()); !errors.Is(err, errTooLarge) {
		t.Fatalf("got %v", err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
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
	if !reflect.DeepEqual(sequence, want) {
		t.Fatalf("rollup sequence %v", sequence)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if err := w.queue.Put([]byte{9, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w, err = Open(dir, "", source, nil, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if w.queue.Depth() != 1 {
		t.Fatalf("depth %d", w.queue.Depth())
	}
	w.drain(t.Context())
	if w.queue.Depth() != 0 {
		t.Fatalf("queue was not consumed")
	}
}

func TestContextSnapshotIncludesOnlyCurrentPeriodsAndLongTerm(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, "", nil, nil, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	day := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	for file, text := range map[string]string{"MEMORY.md": "stable preference", "2026-12-02.md": "day", "2026-11-w49.md": "week", "2026-12.md": "month", "2026-12-01.md": "old day"} {
		if err := os.WriteFile(filepath.Join(dir, "memory", file), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	first := readContext(t.Context(), w.longTerm, w.files, day, zap.NewNop())
	if strings.Contains(first, "old day") || !strings.Contains(first, "stable preference") || !strings.Contains(first, "2026-11-w49.md") || !strings.Contains(first, "2026-12.md") || !strings.Contains(first, "2026-12-02.md") {
		t.Fatalf("snapshot: %s", first)
	}
	if err := appendBlock(w.files, "2026-12-02.md", "epoch 1 1", "clarification"); err != nil {
		t.Fatal(err)
	}
	second := readContext(t.Context(), w.longTerm, w.files, day, zap.NewNop())
	var notes []note
	if err := json.Unmarshal([]byte(second), &notes); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 4 || notes[1] != (note{"2026-12-02.md", "day\n\nclarification\n" + markerLine("epoch 1 1") + "\n"}) {
		t.Fatalf("updated snapshot: %s", second)
	}
}

func TestSplitMemoryAndQueue(t *testing.T) {
	work, data := t.TempDir(), t.TempDir()
	w, err := Open(work, data, nil, nil, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	day := time.Now().Format(time.DateOnly) + ".md"
	for path, body := range map[string]string{
		filepath.Join(work, "memory", "MEMORY.md"): "long term note",
		filepath.Join(work, "memory", day):         "old layout note",
		filepath.Join(data, "memory", "MEMORY.md"): "not long term",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := appendBlock(w.files, day, "epoch 1 1", "private period note"); err != nil {
		t.Fatal(err)
	}
	if err := w.queue.Put([]byte{1, 0, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{w.Context(t.Context()), ReadContext(t.Context(), work, data, zap.NewNop())} {
		if !strings.Contains(got, "long term note") || !strings.Contains(got, "private period note") || strings.Contains(got, "old layout note") || strings.Contains(got, "not long term") {
			t.Fatalf("unexpected split memory snapshot: %s", got)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "queue", "memory", "worker.lock")); err != nil {
		t.Fatal(err)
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
		name     string
		response error
		invalid  bool
	}{
		{name: "success"},
		{name: "invalid reference", invalid: true},
		{name: "image read failed", response: vision.ErrImageNotFound},
		{name: "request budget exceeded", response: conversation.ErrCompactionInputTooLarge},
		{name: "send failed", response: errors.New("offline send failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			src := &fakeEpochSource{
				e: conversation.Epoch{ID: 7, OwnedAfterID: 1, MemoryVersion: 1, CurrentVersion: 4, Summary: literal},
				rows: []conversation.StoredTurn{
					{ID: 1, ImageIDs: []string{second}, Turn: conversation.Turn{User: "old caption", Assistant: "old context"}},
					{ID: 2, Turn: conversation.Turn{User: literal}},
					{ID: 3, ImageIDs: []string{first, second}, Turn: conversation.Turn{User: "New caption"}},
					{ID: 4, ImageIDs: []string{second}},
				},
			}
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
					len(got.Turns) != 4 || got.Turns[0].New || !reflect.DeepEqual(got.Turns[0].ImageIDs, []string{second}) || len(got.Turns[1].ImageIDs) != 0 ||
					!got.Turns[2].New || !reflect.DeepEqual(got.Turns[2].ImageIDs, []string{first, second}) || !reflect.DeepEqual(got.Turns[3].ImageIDs, []string{second}) {
					t.Fatalf("wrong daily attachment provenance: %+v, %v", got, ids)
				}
				return addition, tc.response
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			path := filepath.Join(dir, "memory", day.Format(time.DateOnly)+".md")
			if err := os.WriteFile(path, []byte(literal), 0600); err != nil {
				t.Fatal(err)
			}
			err = w.extract(ctx, src.e.ID, day)
			wantCalls := 1
			if tc.invalid {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatalf("got %d summary calls, want %d", calls, wantCalls)
			}
			content, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.invalid || tc.response != nil {
				if err == nil || string(content) != literal || advances != 0 || src.e.MemoryVersion != 1 {
					t.Fatalf("failure changed daily or watermark: %v, %d", err, advances)
				}
				return
			}
			if err != nil || advances != 1 || src.e.MemoryVersion != 4 || !strings.Contains(string(content), addition) {
				t.Fatalf("daily extraction did not save reference and advance: %v, %d", err, advances)
			}
		})
	}
}

func TestExtractCountsNearCapacityWithSummaryModel(t *testing.T) {
	// The assembled JSON approaches the byte cap and exceeds the old token
	// estimate. Repetition is intentional so the real codec fits the budget.
	const line = "中华人民共和国 OpenAI\n"
	user := strings.Repeat(line, (requestBudget-1024)/(len(line)+1))
	payload := dailyInput{Turns: []memoryTurn{{ID: 1, User: user, Unfinished: true, New: true}}}
	body, err := json.Marshal(payload)
	if err != nil || len(body) < requestBudget-2048 || len(body) > requestBudget ||
		estimateRequestTokens(body) <= requestTokenBudget {
		t.Fatalf("invalid fixture: %d bytes: %v", len(body), err)
	}

	for _, tc := range []struct {
		name string
		base string
		want bool
	}{
		{"public summary model", "https://api.openai.com/v1", true},
		{"compatible summary model", "https://summary.invalid/v1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, err := model.NewOpenAI(tc.base, "gpt-4o", "fixture", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			source := &fakeEpochSource{e: conversation.Epoch{ID: 1, CurrentVersion: 1},
				rows: []conversation.StoredTurn{{ID: 1, Turn: conversation.Turn{User: user}}}}
			requested, advanced := false, false
			count := provider.TextCounter()
			var counted []int
			if count != nil {
				localCount := count
				count = func(text string) (int64, bool) {
					counted = append(counted, len(text))
					return localCount(text)
				}
			}
			w, err := Open(t.TempDir(), "", source, func(context.Context, int64, int64) error {
				advanced = true
				return nil
			}, func(_ context.Context, kind, input string) (string, error) {
				requested = true
				if kind != "day" || input != string(body) {
					t.Fatalf("unexpected %s request (%d bytes)", kind, len(input))
				}
				return noChange, nil
			}, zap.NewNop(), WithTextCounter(count))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			err = w.extract(t.Context(), 1, time.Now())
			if tc.want {
				if err != nil || !requested || !advanced {
					t.Fatalf("request=%t advance=%t: %v", requested, advanced, err)
				}
				part, _ := json.Marshal(payload.Turns[0])
				base, _ := json.Marshal(dailyInput{})
				if want := []int{len(base), len(part), len(body)}; !reflect.DeepEqual(counted, want) {
					t.Fatalf("counted JSON sizes = %v, want %v", counted, want)
				}
			} else if !errors.Is(err, errTooLarge) || requested || advanced {
				t.Fatalf("request=%t advance=%t: %v", requested, advanced, err)
			}
		})
	}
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
	for _, payload := range []string{"fits bytes", strings.Repeat("a", requestBudget)} {
		if _, err := w.request(t.Context(), "week", payload); !errors.Is(err, errTooLarge) {
			t.Fatalf("request with %d payload bytes: %v", len(payload), err)
		}
	}
}
