package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf16"
)

type modelFunc func(context.Context, []Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, messages []Message) (string, error) {
	return f(ctx, messages)
}

type fakeHistory struct {
	turns      []StoredTurn
	state      ContextState
	readErr    error
	writeErr   error
	readKey    Key
	writeKey   Key
	oldestRead int
	writes     int
	saves      int
	beforeSave func()
}

func (h *fakeHistory) LoadContext(_ context.Context, key Key) (ContextState, error) {
	h.readKey = key
	return h.state, h.readErr
}

func (h *fakeHistory) OldestTurns(_ context.Context, key Key, afterID, lastID int64, limit int) ([]StoredTurn, error) {
	h.readKey = key
	h.oldestRead++
	start := sort.Search(len(h.turns), func(i int) bool { return h.turns[i].ID > afterID })
	end := start
	for end < len(h.turns) && end-start < limit && h.turns[end].ID <= lastID {
		end++
	}
	return h.turns[start:end], nil
}

func (h *fakeHistory) NewestTurns(_ context.Context, _ Key, afterID, lastID int64, limit int) ([]StoredTurn, error) {
	var page []StoredTurn
	for i := len(h.turns) - 1; i >= 0 && len(page) < limit; i-- {
		turn := h.turns[i]
		if turn.ID > afterID && turn.ID <= lastID {
			page = append(page, turn)
		}
	}
	return page, nil
}

func (h *fakeHistory) SaveCompaction(_ context.Context, _ Key, expected ContextState, throughID int64, summary string) (bool, error) {
	h.saves++
	if h.beforeSave != nil {
		h.beforeSave()
	}
	if h.state.ThroughID != expected.ThroughID || h.state.Summary != expected.Summary {
		return false, nil
	}
	h.state.ThroughID, h.state.Summary = throughID, summary
	return true, nil
}

func (h *fakeHistory) ResetContext(_ context.Context, _ Key) error {
	h.state.ThroughID, h.state.Summary = h.state.LastID, ""
	return nil
}

func (h *fakeHistory) seed(turn Turn) {
	// Use gapped IDs to model rows interleaved with other conversations.
	h.state.LastID += 2
	h.turns = append(h.turns, StoredTurn{ID: h.state.LastID, Turn: turn})
}

func (h *fakeHistory) Append(_ context.Context, key Key, turn Turn) error {
	h.writeKey = key
	h.writes++
	if h.writeErr != nil {
		return h.writeErr
	}
	h.seed(turn)
	return nil
}

func TestActiveHistoryAndFailedTurn(t *testing.T) {
	const turnCount = 2*historyPageSize + 3
	key := Key{ChatID: -1001234567890, ThreadID: 42}
	history := &fakeHistory{}
	var request []Message
	session := New(modelFunc(func(_ context.Context, got []Message) (string, error) {
		request = got
		switch got[len(got)-1].Content {
		case "fail":
			return "", errors.New("test failure")
		case "empty":
			return " \n ", nil
		}
		return " answer ", nil
	}), history, key)
	for i := range turnCount {
		if got, err := session.Reply(t.Context(), fmt.Sprint(i)); err != nil || got != "answer" {
			t.Fatalf("reply=%q err=%v", got, err)
		}
	}
	for _, input := range []string{"fail", "empty"} {
		if got, err := session.Reply(t.Context(), input); err == nil || got != "" {
			t.Fatalf("input %q: reply=%q err=%v, want failure", input, got, err)
		}
	}
	if history.writes != turnCount || len(history.turns) != turnCount {
		t.Fatalf("model failure wrote history: attempts=%d turns=%d", history.writes, len(history.turns))
	}
	readsBefore := history.oldestRead
	if _, err := session.Reply(t.Context(), " next "); err != nil {
		t.Fatal(err)
	}
	if history.readKey != key || history.writeKey != key || history.oldestRead-readsBefore != 3 {
		t.Fatalf("read scope=%+v write scope=%+v pages=%d", history.readKey, history.writeKey, history.oldestRead-readsBefore)
	}
	var want []Message
	for i := range turnCount {
		want = append(want, Message{Role: "user", Content: fmt.Sprint(i)}, Message{Role: "assistant", Content: "answer"})
	}
	want = append(want, Message{Role: "user", Content: "next"})
	if !slices.Equal(request, want) {
		t.Fatalf("model context = %+v, want %+v", request, want)
	}
	if got := history.turns[len(history.turns)-1].Turn; got != (Turn{User: "next", Assistant: "answer"}) {
		t.Fatalf("last stored turn = %+v", got)
	}
}

func TestHistoryFailures(t *testing.T) {
	diskErr := errors.New("test storage failure")
	for _, tc := range []struct {
		name                  string
		readErr, writeErr     error
		wantModel, wantWrites int
	}{
		{name: "read", readErr: diskErr},
		{name: "write", writeErr: diskErr, wantModel: 1, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{readErr: tc.readErr, writeErr: tc.writeErr}
			modelCalls := 0
			session := New(modelFunc(func(context.Context, []Message) (string, error) {
				modelCalls++
				return "answer", nil
			}), history, Key{ChatID: -1001234567890, ThreadID: 42})
			got, err := session.Reply(t.Context(), "question")
			if got != "" || !errors.Is(err, ErrHistory) || !errors.Is(err, diskErr) {
				t.Fatalf("reply=%q err=%v, want empty reply and ErrHistory", got, err)
			}
			if modelCalls != tc.wantModel || history.writes != tc.wantWrites || len(history.turns) != 0 {
				t.Fatalf("model calls=%d write attempts=%d stored turns=%d", modelCalls, history.writes, len(history.turns))
			}
		})
	}
}
func TestTextLimit(t *testing.T) {
	for _, input := range []string{strings.Repeat("a", 4096), strings.Repeat("a", 4097), strings.Repeat("a", 4095) + "😀", strings.Repeat("😀", 2100)} {
		output := limit(input)
		if n := len(utf16.Encode([]rune(output))); n > maxTextUnits {
			t.Fatalf("limit returned %d UTF-16 units", n)
		}
		if len(utf16.Encode([]rune(input))) <= maxTextUnits && output != input {
			t.Fatal("changed an in-limit message")
		}
		if output != input && !strings.HasSuffix(output, "…") {
			t.Fatal("missing truncation marker")
		}
	}
}
