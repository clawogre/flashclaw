package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

type modelFunc func(context.Context, []Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, messages []Message) (string, error) {
	return f(ctx, messages)
}

type fakeHistory struct {
	turns     []Turn
	readErr   error
	writeErr  error
	readKey   Key
	writeKey  Key
	readLimit int
	writes    int
}

func (h *fakeHistory) Recent(_ context.Context, key Key, limit int) ([]Turn, error) {
	h.readKey, h.readLimit = key, limit
	return h.turns[max(0, len(h.turns)-limit):], h.readErr
}

func (h *fakeHistory) Append(_ context.Context, key Key, turn Turn) error {
	h.writeKey = key
	h.writes++
	if h.writeErr != nil {
		return h.writeErr
	}
	h.turns = append(h.turns, turn)
	return nil
}

func TestBoundedHistoryAndFailedTurn(t *testing.T) {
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
	for i := range maxTurns + 3 {
		if got, err := session.Reply(t.Context(), fmt.Sprint(i)); err != nil || got != "answer" {
			t.Fatalf("reply=%q err=%v", got, err)
		}
	}
	for _, input := range []string{"fail", "empty"} {
		if got, err := session.Reply(t.Context(), input); err == nil || got != "" {
			t.Fatalf("input %q: reply=%q err=%v, want failure", input, got, err)
		}
	}
	if history.writes != maxTurns+3 || len(history.turns) != maxTurns+3 {
		t.Fatalf("model failure wrote history: attempts=%d turns=%d", history.writes, len(history.turns))
	}
	if _, err := session.Reply(t.Context(), " next "); err != nil {
		t.Fatal(err)
	}
	if history.readKey != key || history.writeKey != key || history.readLimit != 10 {
		t.Fatalf("wrong history scope: read=%+v write=%+v limit=%d", history.readKey, history.writeKey, history.readLimit)
	}
	var want []Message
	for i := 3; i < maxTurns+3; i++ {
		want = append(want, Message{Role: "user", Content: fmt.Sprint(i)}, Message{Role: "assistant", Content: "answer"})
	}
	want = append(want, Message{Role: "user", Content: "next"})
	if !slices.Equal(request, want) {
		t.Fatalf("model context = %+v, want %+v", request, want)
	}
	if got := history.turns[len(history.turns)-1]; got != (Turn{User: "next", Assistant: "answer"}) {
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
			if got != "" || !errors.Is(err, ErrHistory) {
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
