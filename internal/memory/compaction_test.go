package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/viking/vikingtest"
	"flashclaw/internal/vision"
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
			dir, store, identity, scope := openTestWorkspace(t, "telegram")
			key := conversation.Key{ChatID: 50, ThreadID: 1}
			history, err := store.BindTextHistory(ctx, identity, nil, key, allowTestScope, false)
			require.NoError(t, err)
			begin := func(text string) int64 {
				t.Helper()
				id, err := history.BeginTurn(ctx, key, text)
				require.NoError(t, err)
				return id
			}
			finish := func(id int64) {
				t.Helper()
				require.NoError(t, history.FinishTurn(ctx, key, id, "historical reply"))
			}
			first := begin("historical input")
			// Tool results trigger automatic compaction, but the sealed epoch
			// must still supply their full text to the memory model.
			calls := []conversation.ToolCall{{ID: "a", Name: "fixture", Arguments: "{}"},
				{ID: "b", Name: "fixture", Arguments: "{}"}, {ID: "c", Name: "fixture", Arguments: "{}"}}
			round, err := history.SaveToolRound(ctx, key, first, "", calls)
			require.NoError(t, err)
			result := strings.Repeat("雪", 70_000)
			for i := range calls {
				require.NoError(t, history.SaveToolResult(ctx, key, first, round, i, result))
			}
			finish(first)
			old, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			if tc.interleave {
				other := identity
				other.Chat = "other-chat"
				otherScope, err := store.Resolve(ctx, other, nil, allowTestScope)
				require.NoError(t, err)
				finishTestTurn(t, store, otherScope, sqlite.Input{Body: "other conversation"}, "silent", time.Now())
			}
			last := begin("retained tail")
			var tailReply string
			if tc.unfinished {
				require.NoError(t, history.Recover(ctx, key))
			} else {
				finish(last)
				tailReply = "historical reply"
			}
			model := &automaticCompactionModel{}
			reply, err := conversation.New(model, history, key).Reply(ctx, "triggering input")
			if err != nil || reply != "new reply" || model.summaries != 1 {
				t.Fatalf("automatic compaction: reply=%q summaries=%d err=%v", reply, model.summaries, err)
			}
			state, err := history.LoadContext(ctx, key)
			require.NoError(t, err)
			require.Equal(t, first, state.ThroughID)
			require.NotEqual(t, old.ID, state.EpochID)
			var extracted []dailyInput
			entries := new(vikingtest.Entries)
			w, err := Open(dir, entries, nil, func(_ context.Context, kind, input string) (string, error) {
				require.Equal(t, "day", kind)
				var got dailyInput
				require.NoError(t, json.Unmarshal([]byte(input), &got))
				extracted = append(extracted, got)
				return `[{"type":"事实","title":"sample note","body":"","refs":[]}]`, nil
			}, zap.NewNop())
			require.NoError(t, err)
			defer w.Close()
			day := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
			for _, id := range []int64{old.ID, state.EpochID} {
				require.NoError(t, w.ExtractWorkspaceEpoch(ctx, store, scope, id, day, nil))
			}

			sealed, err := store.Epoch(ctx, scope, old.ID)
			require.NoError(t, err)
			require.Equal(t, last, sealed.StableThrough)
			require.Equal(t, last, sealed.MemorizedThrough)
			next, err := store.Epoch(ctx, scope, state.EpochID)
			require.NoError(t, err)
			require.Equal(t, last, next.OwnedAfter)
			require.Greater(t, next.StableThrough, last)
			require.Equal(t, next.StableThrough, next.MemorizedThrough)
			require.Len(t, extracted, 2)
			require.Len(t, extracted[0].Turns, 2)
			firstInput := extracted[0].Turns[0]
			require.Len(t, firstInput.Steps, 2)
			require.Equal(t, memoryStep{Kind: "input", Text: "historical input"}, firstInput.Steps[0])
			tools := firstInput.Steps[1]
			require.Equal(t, "tool_round", tools.Kind)
			require.Len(t, tools.Calls, len(calls))
			for i, call := range tools.Calls {
				require.Equal(t, calls[i].Name, call.Name)
				require.Equal(t, calls[i].Arguments, call.Arguments)
				require.True(t, call.Result != nil && *call.Result == result, "tool %d result must arrive intact", i)
			}
			firstInput.Steps = nil
			require.Equal(t, memoryTurn{ID: first, Assistant: "historical reply", New: true}, firstInput)
			require.Equal(t, memoryTurn{ID: last, User: "retained tail", Assistant: tailReply, Unfinished: tc.unfinished, New: true}, extracted[0].Turns[1])
			require.Equal(t, "compressed history", extracted[1].PreviousSummary)
			require.Equal(t, []memoryTurn{
				{ID: last, User: "retained tail", Assistant: tailReply, Unfinished: tc.unfinished},
				{ID: next.StableThrough, User: "triggering input", Assistant: "new reply", New: true},
			}, extracted[1].Turns)
		})
	}
}

type countedImageReads struct {
	vision.Storage
	reads map[string]int
}

func (s countedImageReads) Get(ctx context.Context, id string) (vision.Image, error) {
	s.reads[id]++
	return s.Storage.Get(ctx, id)
}

func TestExtractSavedImageLookupsFromSQLite(t *testing.T) {
	for _, scenario := range []string{"success", "missing image", "upstream input limit", "send failure", "invalid output"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			day := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
			dir, store, identity, scope := openTestWorkspace(t, "telegram")
			root, err := os.OpenRoot(dir)
			require.NoError(t, err)
			defer root.Close()
			_, images, err := store.OpenMedia(sqlite.MediaRoots{Images: root, Attachments: root}, scope)
			require.NoError(t, err)
			put := func(width int) string {
				t.Helper()
				var b bytes.Buffer
				require.NoError(t, png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, width, 2))))
				id, err := images.Put(ctx, &b)
				require.NoError(t, err)
				return id
			}
			retrieved := put(2)
			if scenario == "missing image" {
				// Only the first image is present, so the fixture can remove its
				// bytes while retaining the registered attachment reference.
				var files []string
				require.NoError(t, fs.WalkDir(root.FS(), "image", func(path string, entry fs.DirEntry, err error) error {
					if err == nil && !entry.IsDir() {
						files = append(files, path)
					}
					return err
				}))
				require.Len(t, files, 1)
				require.NoError(t, root.Remove(files[0]))
			}
			initial := put(3)
			literal := "image://" + strings.Repeat("0", 40) + ".png"
			oldBody := strings.Repeat("雪", (1<<20)/3+1)
			first := finishTestTurn(t, store, scope, sqlite.Input{Body: oldBody, ImageIDs: []string{initial}}, "silent", day)
			epoch, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.NoError(t, store.MemorizeNoChange(ctx, scope, epoch.ID, 0, first))
			for range pageSize - 1 {
				finishTestTurn(t, store, scope, sqlite.Input{Body: literal}, "silent", day)
			}
			other := identity
			other.Chat = "other-chat"
			otherScope, err := store.Resolve(ctx, other, nil, allowTestScope)
			require.NoError(t, err)
			finishTestTurn(t, store, otherScope, sqlite.Input{Body: "other conversation"}, "silent", day)

			// Malformed typed attachments are rejected at the shared store's
			// write boundary, before they can become pending memory work.
			before, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			_, err = store.StartTurn(ctx, scope, sqlite.Input{ImageIDs: []string{"invalid"}}, false, day)
			require.ErrorIs(t, err, vision.ErrInvalidID)
			after, err := store.ActiveEpoch(ctx, scope)
			require.NoError(t, err)
			require.Equal(t, before, after)

			caption := literal + "\n\nOriginal caption"
			last, err := store.StartTurn(ctx, scope, sqlite.Input{Body: caption, ImageIDs: []string{initial}}, false, day)
			require.NoError(t, err)
			round, err := store.AppendToolRound(ctx, scope, last, "", []sqlite.Call{
				{ProviderID: "a", Name: "get_image", Arguments: "{}"},
				{ProviderID: "b", Name: "read_file", Arguments: "{}"},
				{ProviderID: "c", Name: "get_image", Arguments: "{}"},
				{ProviderID: "d", Name: "get_image", Arguments: "{}"},
			})
			require.NoError(t, err)
			require.NoError(t, store.RecordToolResult(ctx, scope, last, round, 0, conversation.ImageToolResult(retrieved), []string{retrieved}))
			require.NoError(t, store.RecordToolResult(ctx, scope, last, round, 1, literal, nil))
			require.NoError(t, store.RecordToolResult(ctx, scope, last, round, 2, conversation.ImageToolResult(initial), []string{initial}))
			require.NoError(t, store.FinishTurn(ctx, scope, last, "silent", nil, day))
			entries := new(vikingtest.Entries)
			w, err := Open(dir, entries, nil, func(context.Context, string, string) (string, error) {
				t.Fatal("typed attachments reached the text summarizer")
				return "", nil
			}, zap.NewNop())
			require.NoError(t, err)
			defer w.Close()
			_, err = entries.Add(ctx, day, literal)
			require.NoError(t, err)

			calls := 0
			counted := countedImageReads{Storage: images, reads: make(map[string]int)}
			addition := "Keep image://" + retrieved
			err = w.ExtractWorkspaceEpoch(ctx, store, scope, epoch.ID, day, func(ctx context.Context, payload string, ids []string) (string, error) {
				calls++
				var input dailyInput
				require.NoError(t, json.Unmarshal([]byte(payload), &input))
				require.Equal(t, literal, input.ExistingDaily)
				require.Len(t, input.Turns, pageSize+1)
				require.Equal(t, memoryTurn{ID: first, User: oldBody, ImageIDs: []string{initial}}, input.Turns[0])
				require.Empty(t, input.Turns[1].ImageIDs)
				require.Equal(t, memoryTurn{ID: last, ImageIDs: []string{initial}, RetrievedImageIDs: []string{retrieved, initial}, New: true, Steps: []memoryStep{
					{Kind: "input", Text: caption, ImageIDs: []string{initial}},
					{Kind: "tool_round", Calls: []memoryToolCall{
						{Name: "get_image", Arguments: "{}", Result: new(conversation.ImageToolResult(retrieved)), ImageIDs: []string{retrieved}},
						{Name: "read_file", Arguments: "{}", Result: new(literal)},
						{Name: "get_image", Arguments: "{}", Result: new(conversation.ImageToolResult(initial)), ImageIDs: []string{initial}},
						{Name: "get_image", Arguments: "{}"},
					}},
				}}, input.Turns[pageSize])
				require.Equal(t, []string{initial, initial, retrieved, initial}, ids)
				_, _, _, err := conversation.TakeSummaryImages(conversation.WithImageStore(ctx, counted), payload, ids)
				if err != nil {
					return "", err
				}
				switch scenario {
				case "upstream input limit":
					return "", conversation.ErrCompactionInputTooLarge
				case "send failure":
					return "", errors.New("synthetic send failure")
				case "invalid output":
					return "not a JSON array", nil
				default:
					encoded, _ := json.Marshal([]memoryEntry{{Type: "事实", Title: "Attachment", Body: addition, Refs: []string{}}})
					return string(encoded), nil
				}
			})
			require.Equal(t, 1, calls)
			latest, readErr := store.Epoch(ctx, scope, epoch.ID)
			require.NoError(t, readErr)
			body, readErr := entries.Existing(ctx, day)
			require.NoError(t, readErr)
			if scenario == "success" {
				require.NoError(t, err)
				require.Equal(t, last, latest.MemorizedThrough)
				require.Contains(t, string(body), addition)
				require.Equal(t, map[string]int{initial: 1, retrieved: 1}, counted.reads)
			} else {
				require.Error(t, err)
				require.Equal(t, first, latest.MemorizedThrough)
				require.Equal(t, literal, string(body))
			}
		})
	}
}

func TestToolErasureWaitsForArchivedExtraction(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	dir, s, _, scope := openTestWorkspace(t, "telegram")
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	_, images, err := s.OpenMedia(sqlite.MediaRoots{Images: root, Attachments: root}, scope)
	require.NoError(t, err)
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewNRGBA(image.Rect(0, 0, 2, 2))))
	imageID, err := images.Put(ctx, &pixels)
	require.NoError(t, err)
	old, err := s.StartTurn(ctx, scope, sqlite.Input{Body: "old input"}, false, now)
	require.NoError(t, err)
	const args = `{"path":"original fixture"}`
	round, err := s.AppendToolRound(ctx, scope, old, "", []sqlite.Call{{ProviderID: "1", Name: "read_file", Arguments: args}, {ProviderID: "2", Name: "get_image", Arguments: `{}`}, {ProviderID: "3", Name: "unrecorded", Arguments: `{}`}})
	require.NoError(t, err)
	require.NoError(t, s.RecordToolResult(ctx, scope, old, round, 0, "original result", nil))
	require.NoError(t, s.RecordToolResult(ctx, scope, old, round, 1, conversation.ImageToolResult(imageID), []string{imageID}))
	require.NoError(t, s.FinishTurn(ctx, scope, old, "silent", nil, now))
	e, err := s.ActiveEpoch(ctx, scope)
	require.NoError(t, err)
	require.NoError(t, s.MemorizeNoChange(ctx, scope, e.ID, 0, old))
	last := finishTestTurn(t, s, scope, sqlite.Input{Body: "new input"}, "silent", now)
	require.NoError(t, s.Compact(ctx, scope, e.ID, last, last, "summary", true, now))
	sweep := func(want int64) {
		t.Helper()
		n, err := s.EraseObsoleteToolCalls(ctx)
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	sweep(0)
	w, err := Open(dir, new(vikingtest.Entries), nil, func(context.Context, string, string) (string, error) {
		t.Fatal("missing image handoff")
		return "", nil
	}, zap.NewNop())
	require.NoError(t, err)
	defer w.Close()
	invoked := false
	require.NoError(t, w.ExtractWorkspaceEpoch(ctx, s, scope, e.ID, now, func(ctx context.Context, payload string, ids []string) (string, error) {
		invoked = true
		var input dailyInput
		require.NoError(t, json.Unmarshal([]byte(payload), &input))
		require.Len(t, input.Turns, 2)
		require.False(t, input.Turns[0].New)
		calls := input.Turns[0].Steps[1].Calls
		require.Equal(t, args, calls[0].Arguments)
		require.Equal(t, new("original result"), calls[0].Result)
		require.Equal(t, []string{imageID}, calls[1].ImageIDs)
		require.Nil(t, calls[2].Result)
		require.Equal(t, []string{imageID}, ids)
		_, _, _, err := conversation.TakeSummaryImages(conversation.WithImageStore(ctx, images), payload, ids)
		return "[]", err
	}))
	require.True(t, invoked)
	sweep(3)
	sweep(0)
	rows, err := s.History(ctx, scope, 0, old, 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	calls := rows[0].Steps[1].Calls
	require.Len(t, calls, 3)
	for _, c := range calls {
		require.NotNil(t, c.ErasedAt)
		require.Equal(t, "{}", c.Arguments)
		require.Nil(t, c.Result)
		require.Empty(t, c.ImageIDs)
		require.NotEqual(t, (sqlite.Call{}).HistoryResult(), c.HistoryResult())
	}
	_, err = images.Get(ctx, imageID)
	require.NoError(t, err)
}
