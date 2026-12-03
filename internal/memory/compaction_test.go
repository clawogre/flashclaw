package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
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
			path := filepath.Join(dir, "db", "history.sqlite3")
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
			if len(extracted) != 2 || !reflect.DeepEqual(extracted[0], []memoryTurn{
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

func TestExtractSavedImageLookupsFromSQLite(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "success"
		if missing {
			name = "missing image"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "db", "history.sqlite3")
			store, err := sqlite.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			var epochID int64
			if err := store.EnableEpochs(ctx, func(id int64) { epochID = id }); err != nil {
				t.Fatal(err)
			}

			images := vision.NewStore(dir, store)
			put := func(width int) string {
				t.Helper()
				var b bytes.Buffer
				if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, width, 2))); err != nil {
					t.Fatal(err)
				}
				id, err := images.Put(ctx, &b)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			initial, retrieved := put(2), put(3)
			unregistered := strings.Repeat("0", 40) + ".png"
			if missing {
				retrieved = unregistered
			}
			key := conversation.Key{ChatID: 50, ThreadID: 1}
			begin := func(k conversation.Key, user string) int64 {
				t.Helper()
				id, err := store.BeginTurn(ctx, k, user)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			finish := func(k conversation.Key, id int64) {
				t.Helper()
				if err := store.FinishTurn(ctx, k, id, "fixture answer"); err != nil {
					t.Fatal(err)
				}
			}
			round := func(k conversation.Key, turn int64, calls []conversation.ToolCall, results ...string) {
				t.Helper()
				id, err := store.SaveToolRound(ctx, k, turn, "", calls)
				if err != nil {
					t.Fatal(err)
				}
				for i, result := range results {
					if err := store.SaveToolResult(ctx, k, turn, id, i, result); err != nil {
						t.Fatal(err)
					}
				}
			}
			call := func(name, id string) conversation.ToolCall {
				return conversation.ToolCall{ID: id, Name: name, Arguments: fmt.Sprintf(`{"image_id":%q}`, id)}
			}
			for range pageSize {
				finish(key, begin(key, "image://"+unregistered))
			}
			other := conversation.Key{ChatID: key.ChatID, ThreadID: 2}
			foreign := begin(other, "Other topic")
			round(other, foreign, []conversation.ToolCall{call("get_image", unregistered)}, conversation.ImageToolResult(unregistered))
			finish(other, foreign)
			captioned := "image://" + unregistered + "\n\nOriginal caption"
			last, err := store.BeginImageTurn(ctx, key, captioned, "", []string{initial})
			if err != nil {
				t.Fatal(err)
			}
			round(key, last, []conversation.ToolCall{
				call("get_image", retrieved), call("read_file", unregistered), call("get_image", unregistered),
				call("get_image", "image://"+initial), call("get_image", unregistered),
			}, conversation.ImageToolResult(retrieved), conversation.ImageToolResult(unregistered), conversation.ImageToolResult(initial), conversation.ImageToolResult(initial))
			round(key, last, []conversation.ToolCall{call("get_image", initial)}, conversation.ImageToolResult(initial))
			finish(key, last)

			reader, err := sqlite.OpenEpochReader(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			w, err := Open(dir, "", reader, store.AdvanceEpochMemory, func(context.Context, string, string) (string, error) {
				t.Fatal("image extraction fell back to text")
				return "", nil
			}, zap.NewNop(), WithDailyImageSummarizer(func(ctx context.Context, input string, ids []string) (string, error) {
				var got dailyInput
				if err := json.Unmarshal([]byte(input), &got); err != nil {
					t.Fatal(err)
				}
				if len(got.Turns) != pageSize+1 || got.Turns[pageSize].User != captioned ||
					!slices.Equal(got.Turns[pageSize].ImageIDs, []string{initial}) ||
					!slices.Equal(got.Turns[pageSize].RetrievedImageIDs, []string{retrieved, initial}) ||
					!slices.Equal(ids, []string{initial, retrieved, initial}) {
					t.Fatal("wrong paged extraction image provenance or order")
				}
				_, _, _, err := conversation.TakeSummaryImages(conversation.WithImageStore(ctx, images), input, ids)
				return "Keep image://" + retrieved, err
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			day := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
			extractErr := w.extract(ctx, epochID, day)
			e, err := reader.Epoch(ctx, epochID)
			if err != nil {
				t.Fatal(err)
			}
			body, readErr := os.ReadFile(filepath.Join(dir, "memory", "2026-12-02.md"))
			if missing {
				if extractErr == nil || e.MemoryVersion != 0 || !errors.Is(readErr, os.ErrNotExist) {
					t.Fatalf("failed image read wrote memory or advanced version: %v, %d, %v", extractErr, e.MemoryVersion, readErr)
				}
				return
			}
			if extractErr != nil || e.MemoryVersion != last || readErr != nil || !strings.Contains(string(body), "Keep image://"+retrieved) {
				t.Fatalf("successful extraction did not save reference and advance: %v, %d, %v", extractErr, e.MemoryVersion, readErr)
			}
			record, err := images.Metadata(ctx, initial)
			if err != nil || record.UseCount != 1 {
				t.Fatalf("duplicate attachment did not share a counted read: %d, %v", record.UseCount, err)
			}
		})
	}
}
