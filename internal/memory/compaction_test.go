package memory

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
)

type automaticCompactionModel struct{ summaries int }

func (m *automaticCompactionModel) Summarize(context.Context, string) (string, error) {
	m.summaries++
	return "compressed history", nil
}

func (*automaticCompactionModel) Complete(context.Context, []conversation.Message) (string, error) {
	return "new reply", nil
}

func TestExtractAfterAutomaticCompaction(t *testing.T) {
	for _, tc := range []struct {
		name       string
		interleave bool
		unfinished bool
	}{
		{name: "contiguous"},
		{name: "interleaved", interleave: true},
		{name: "interleaved with unfinished tail", interleave: true, unfinished: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "history.sqlite3")
			store, err := sqlite.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var notices []int64
			if err := store.EnableEpochs(ctx, func(id int64) { notices = append(notices, id) }); err != nil {
				t.Fatal(err)
			}
			key := conversation.Key{ChatID: 50, ThreadID: 1}
			begin := func(k conversation.Key, text string) int64 {
				t.Helper()
				id, err := store.BeginTurn(ctx, k, text)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			finish := func(k conversation.Key, id int64) {
				t.Helper()
				if err := store.FinishTurn(ctx, k, id, "historical reply"); err != nil {
					t.Fatal(err)
				}
			}
			first := begin(key, "historical input")
			// Tool results exceed the active context budget, but are not part
			// of the snapshot supplied to the memory model.
			calls := []conversation.ToolCall{{ID: "a", Name: "fixture", Arguments: "{}"},
				{ID: "b", Name: "fixture", Arguments: "{}"}, {ID: "c", Name: "fixture", Arguments: "{}"}}
			round, err := store.SaveToolRound(ctx, key, first, "", calls)
			if err != nil {
				t.Fatal(err)
			}
			result := strings.Repeat("雪", 70_000)
			for i := range calls {
				if err := store.SaveToolResult(ctx, key, first, round, i, result); err != nil {
					t.Fatal(err)
				}
			}
			finish(key, first)
			if len(notices) != 1 {
				t.Fatalf("expected the first completed turn to publish one epoch: %v", notices)
			}
			oldID := notices[0]
			last := begin(key, "retained tail")
			var tailReply string
			if !tc.unfinished {
				finish(key, last)
				tailReply = "historical reply"
			}
			if tc.interleave {
				other := conversation.Key{ChatID: key.ChatID, ThreadID: 2}
				finish(other, begin(other, "other topic"))
			}
			model := &automaticCompactionModel{}
			reply, err := conversation.New(model, store, key).Reply(ctx, "triggering input")
			if err != nil || reply != "new reply" || model.summaries != 1 {
				t.Fatalf("automatic compaction: reply=%q summaries=%d err=%v", reply, model.summaries, err)
			}
			if len(notices) < 3 || notices[len(notices)-2] != oldID || notices[len(notices)-1] == oldID {
				t.Fatalf("expected old epoch seal and new epoch reply: %v", notices)
			}
			newID := notices[len(notices)-1]
			reader, err := sqlite.OpenEpochReader(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			var extracted [][]memoryTurn
			w, err := Open(dir, "", reader, store.AdvanceEpochMemory, func(_ context.Context, kind, input string) (string, error) {
				var got dailyInput
				if kind != "day" || json.Unmarshal([]byte(input), &got) != nil {
					t.Fatal("invalid daily extraction input")
				}
				extracted = append(extracted, got.Turns)
				return "- sample note", nil
			}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
			for _, id := range []int64{oldID, newID} {
				if err := w.extract(ctx, id, day); err != nil {
					t.Fatalf("extract epoch %d: %v", id, err)
				}
			}
			old, err := reader.Epoch(ctx, oldID)
			if err != nil || old.CurrentVersion != last || old.MemoryVersion != last {
				t.Fatalf("sealed epoch must end at turn %d: %+v, %v", last, old, err)
			}
			next, err := reader.Epoch(ctx, newID)
			if err != nil || next.OwnedAfterID != last || next.CurrentVersion <= last || next.MemoryVersion != next.CurrentVersion {
				t.Fatalf("new epoch must inherit through turn %d: %+v, %v", last, next, err)
			}
			if len(extracted) != 2 || !slices.Equal(extracted[0], []memoryTurn{
				{ID: first, User: "historical input", Assistant: "historical reply", New: true},
				{ID: last, User: "retained tail", Assistant: tailReply, Unfinished: tc.unfinished, New: true},
			}) {
				t.Fatalf("unexpected old epoch extraction: %+v", extracted)
			}
			if got := extracted[1]; len(got) != 2 || got[0].ID != last || got[0].New ||
				got[1].User != "triggering input" || !got[1].New {
				t.Fatalf("new epoch must inherit the tail without extracting it again: %+v", got)
			}
		})
	}
}
