package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf16"
)

type modelFunc func(context.Context, []Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, messages []Message) (string, error) {
	return f(ctx, messages)
}

func TestBoundedHistoryAndFailedTurn(t *testing.T) {
	var request []Message
	session := New(modelFunc(func(_ context.Context, got []Message) (string, error) {
		request = got
		if got[len(got)-1].Content == "fail" {
			return "", errors.New("test failure")
		}
		return " answer ", nil
	}))
	for i := range maxTurns + 3 {
		if got, err := session.Reply(t.Context(), fmt.Sprint(i)); err != nil || got != "answer" {
			t.Fatalf("reply=%q err=%v", got, err)
		}
	}
	if _, err := session.Reply(t.Context(), "fail"); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := session.Reply(t.Context(), "next"); err != nil {
		t.Fatal(err)
	}
	if len(request) != 2*maxTurns+1 || request[0] != (Message{Role: "user", Content: "3"}) || request[len(request)-1] != (Message{Role: "user", Content: "next"}) {
		t.Fatalf("unexpected model context: %+v", request)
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
