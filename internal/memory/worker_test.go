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
	if !strings.Contains(second, "clarification") || strings.Contains(second, blockPrefix) {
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
