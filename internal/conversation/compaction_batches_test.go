package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestCompactionBudgetsEscapedJSON(t *testing.T) {
	history := &fakeHistory{}
	history.seed(Turn{User: "archived", Assistant: "archive reply"})
	history.state.ThroughID = history.state.LastID
	escaped := strings.Repeat("\x00", 6_000)
	summary := "prior summary " + escaped
	history.state.Summary = summary
	var turns []transcriptTurn
	const literal = "<file>&\u2028\u2029"
	for i := range 100 {
		turn := Turn{
			User:      fmt.Sprintf("turn %d %s%s", i, literal, strings.Repeat("\x01\"\\\n", 80)),
			Assistant: "answer",
		}
		if i%2 == 0 {
			turn.Assistant = ""
		}
		history.seed(turn)
		turns = append(turns, transcriptTurn{Turn: turn, Unfinished: i%2 == 0})
	}
	var seen, calls int
	model := summarizingModel{summarize: func(_ context.Context, transcript string) (string, error) {
		got := decodeTranscript(t, transcript)
		end := seen + len(got.Turns)
		if got.PreviousSummary != summary || got.Continuation != nil || end > len(turns) || end == seen ||
			!slices.Equal(got.Turns, turns[seen:end]) {
			t.Fatal("escaped strings changed the history or split an ordinary turn")
		}
		if !strings.Contains(transcript, literal) || !strings.Contains(transcript, `\u0001`) {
			t.Fatal("transcript should escape control characters and preserve HTML and Unicode text")
		}
		seen = end
		calls++
		summary = fmt.Sprintf("summary %d %s", calls, escaped)
		return summary, nil
	}}
	result, err := New(model, history, Key{}).Compact(t.Context())
	if err != nil || result.Outcome != CompactionApplied || calls < 2 || seen != len(turns) || history.saves != 1 {
		t.Fatalf("result=%+v calls=%d turns=%d saves=%d err=%v", result, calls, seen, history.saves, err)
	}
}

func TestCompactionContinuesLongTurnsInOrder(t *testing.T) {
	for _, tc := range []struct {
		name       string
		turn       Turn
		unfinished bool
	}{
		{name: "JSON escape expansion", turn: Turn{User: strings.Repeat("\x00", 20_000), Assistant: "after the controls"}},
		{name: "multilingual user and assistant", turn: Turn{
			User:      strings.Repeat("用户🙂é\"\n", 8_000),
			Assistant: strings.Repeat("رد雪🦊\\\t", 10_000),
		}},
		{name: "unfinished batch of inputs", unfinished: true, turn: Turn{
			User: strings.Repeat(strings.Repeat("用户🙂\x00\n", 600)+"\n\n", 9),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{}
			want := []transcriptTurn{
				{Turn: Turn{User: "preceding question", Assistant: "preceding answer"}},
				{Turn: tc.turn, Unfinished: tc.unfinished},
				{Turn: Turn{User: "following question", Assistant: "following answer"}},
				{Turn: Turn{User: "last question", Assistant: "last answer"}},
			}
			for _, turn := range want {
				history.seed(turn.Turn)
			}
			var seen []transcriptTurn
			var user, assistant strings.Builder
			var parts, calls int
			final := false
			summary := ""
			model := summarizingModel{summarize: func(_ context.Context, transcript string) (string, error) {
				got := decodeTranscript(t, transcript)
				if got.PreviousSummary != summary || history.saves != 0 {
					t.Fatal("missing rolling summary or saved before all batches")
				}
				if got.Continuation == nil {
					if parts != 0 && !final {
						t.Fatal("ordinary turns arrived before the fragmented turn finished")
					}
					seen = append(seen, got.Turns...)
				} else {
					parts++
					if len(seen) != 1 || final || got.Continuation.Part != parts || len(got.Turns) != 1 {
						t.Fatal("unexpected turn or continuation sequence")
					}
					fragment := got.Turns[0]
					if fragment.Unfinished != tc.unfinished || fragment.Turn == (Turn{}) ||
						(assistant.Len() > 0 && fragment.User != "") ||
						(fragment.Assistant != "" && user.Len()+len(fragment.User) != len(tc.turn.User)) {
						t.Fatal("a continuation changed the turn status or text order")
					}
					user.WriteString(fragment.User)
					assistant.WriteString(fragment.Assistant)
					final = got.Continuation.Final
					if final {
						seen = append(seen, transcriptTurn{Turn: Turn{User: user.String(), Assistant: assistant.String()}, Unfinished: fragment.Unfinished})
					}
				}
				calls++
				summary = fmt.Sprint("rolling summary ", calls)
				return summary, nil
			}}
			result, err := New(model, history, Key{}).Compact(t.Context())
			if err != nil || result.Outcome != CompactionApplied || !final || parts < 2 || !slices.Equal(seen, want) ||
				history.saves != 1 || history.state.ThroughID != history.state.LastID || history.state.Summary != summary {
				t.Fatalf("incomplete compaction: result=%+v err=%v parts=%d turns=%d saves=%d", result, err, parts, len(seen), history.saves)
			}
		})
	}
}

func TestCompactionRejectsPriorSummaryWithNoTranscriptSpace(t *testing.T) {
	history := &fakeHistory{}
	history.seed(Turn{User: "previous turn"})
	history.state.ThroughID = history.state.LastID
	// Accepted by the old summary estimate, but it cannot fit when escaped.
	history.state.Summary = strings.Repeat("\x00", 16_100)
	history.seed(Turn{User: "active turn", Assistant: "answer"})
	original := history.state
	model := summarizingModel{summarize: func(context.Context, string) (string, error) {
		t.Fatal("sent a transcript whose summary alone exceeds the budget")
		return "", nil
	}}
	if _, err := New(model, history, Key{}).Compact(t.Context()); !errors.Is(err, ErrCompaction) || !errors.Is(err, errTranscriptOverBudget) {
		t.Fatalf("compaction error = %v", err)
	}
	if history.state != original || history.saves != 0 {
		t.Fatal("compaction changed the active history")
	}
}
