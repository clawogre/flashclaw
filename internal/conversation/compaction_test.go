package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

type summarizingModel struct {
	modelFunc
	summarize func(context.Context, string) (string, error)
}

func (m summarizingModel) Summarize(ctx context.Context, transcript string) (string, error) {
	return m.summarize(ctx, transcript)
}

func decodeTranscript(t *testing.T, transcript string) compactionTranscript {
	t.Helper()
	if tokens := estimateMessage(transcript); tokens > compactionBatchTokens || !utf8.ValidString(transcript) {
		t.Fatalf("invalid transcript or over budget (%d estimated tokens)", tokens)
	}
	var got compactionTranscript
	if err := json.Unmarshal([]byte(transcript), &got); err != nil {
		t.Fatalf("decode transcript: %v", err)
	}
	return got
}

func TestReplyCompactionThreshold(t *testing.T) {
	const question = "next user input"
	for _, tc := range []struct {
		name      string
		extra     int
		summarize bool
	}{
		{name: "exactly at budget"},
		{name: "one token above budget", extra: 1, summarize: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{}
			past := Turn{Assistant: "past answer"}
			budget := contextTokenBudget - estimateMessage(question) - estimateMessage(past.Assistant) - messageFramingTokens
			past.User = strings.Repeat("a", 4*int(budget)+tc.extra)
			history.seed(past)
			var user, assistant strings.Builder
			var parts int
			var summarized bool
			model := summarizingModel{
				modelFunc: func(_ context.Context, messages []Message) (string, error) {
					if summarized != tc.summarize {
						t.Fatalf("normal completion started with summarized=%v", summarized)
					}
					want := []Message{{Role: "user", Content: past.User}, {Role: "assistant", Content: past.Assistant}, {Role: "user", Content: question}}
					if summarized {
						want = []Message{{Role: "assistant", Content: summaryHistoryHeading + "short summary"}, {Role: "user", Content: question}}
					}
					if !slices.Equal(messages, want) {
						t.Fatal("unexpected request after budget check")
					}
					return "reply", nil
				},
				summarize: func(_ context.Context, transcript string) (string, error) {
					got := decodeTranscript(t, transcript)
					wantPrevious := ""
					if parts != 0 {
						wantPrevious = "short summary"
					}
					parts++
					if summarized || got.PreviousSummary != wantPrevious || len(got.Turns) != 1 ||
						got.Turns[0].Unfinished || got.Continuation == nil || got.Continuation.Part != parts {
						t.Fatal("invalid continuation sequence for the large turn")
					}
					user.WriteString(got.Turns[0].User)
					assistant.WriteString(got.Turns[0].Assistant)
					summarized = got.Continuation.Final
					return "short summary", nil
				},
			}
			if _, err := New(model, history, Key{}).Reply(t.Context(), question); err != nil {
				t.Fatal(err)
			}
			if tc.summarize && (parts < 2 || user.String() != past.User || assistant.String() != past.Assistant) {
				t.Fatal("compaction did not send the entire large turn in bounded fragments")
			}
		})
	}
}

func TestEstimateMessage(t *testing.T) {
	if got := estimateMessage("abcde", "雪☀", "😀"); got != messageFramingTokens+2+2+2 {
		t.Fatalf("mixed message estimate = %d", got)
	}
}

func TestEstimateUnfinishedTurnIncludesEscapedInputAndMarker(t *testing.T) {
	turn := Turn{User: "\x00雪\n\""}
	want := estimateMessage(unfinishedHistoryHeading, `"\u0000雪\n\""`)
	if got := estimateTurn(StoredTurn{Turn: turn}); got != want {
		t.Fatalf("unfinished estimate = %d, want %d", got, want)
	}
}

func TestReplyAutoCompactsInBatchesAndRebuilds(t *testing.T) {
	const priorSummary = "summary from a prior compaction"
	const initialInput = "initial input"
	history := &fakeHistory{}
	history.seed(Turn{User: "archived question", Assistant: "archived reply"})
	history.state.ThroughID, history.state.Summary = history.state.LastID, priorSummary
	var prefix []transcriptTurn
	for i := range 112 {
		turn := Turn{User: fmt.Sprintf("turn %d %s", i, strings.Repeat("x", 3800)), Assistant: strings.Repeat("y", 3850)}
		if i == 0 {
			turn.Assistant = ""
		}
		history.seed(turn)
		prefix = append(prefix, transcriptTurn{Turn: turn, Unfinished: i == 0})
	}
	wantThrough := history.state.LastID
	var tail []Turn
	for i := range compactionTailTurns {
		turn := Turn{User: fmt.Sprintf("recent %d", i), Assistant: fmt.Sprintf("verbatim reply %d", i)}
		history.seed(turn)
		tail = append(tail, turn)
	}
	snapshot := history.state
	currentIndex := len(history.turns)
	// Simulate a same-key insert that bypasses the serial session. The new
	// row is ordered after the current input and belongs to a later snapshot.
	later := Turn{User: "arrived after the current input", Assistant: "still raw"}
	history.beforeSave = func() { history.seed(later) }

	var events []string
	var batchCount, visited, followUps int
	rolling := priorSummary
	model := summarizingModel{
		summarize: func(_ context.Context, transcript string) (string, error) {
			if len(events) == 0 || events[0] != "start" || history.saves != 0 || history.state.ThroughID != snapshot.ThroughID ||
				history.state.Summary != snapshot.Summary || followUps != 0 {
				t.Fatal("compaction advanced state or consumed follow-ups during summarization")
			}
			if len(history.turns) != currentIndex+1 || history.turns[currentIndex].Turn != (Turn{User: initialInput}) {
				t.Fatal("current input was not saved before compaction")
			}
			got := decodeTranscript(t, transcript)
			end := visited + len(got.Turns)
			if end > len(prefix) || end == visited || !slices.Equal(got.Turns, prefix[visited:end]) {
				t.Fatalf("wrong raw pair range in batch %d (%d:%d)", batchCount, visited, end)
			}
			if got.PreviousSummary != rolling || strings.Count(transcript, rolling) != 1 {
				t.Fatalf("batch %d did not include the previous summary exactly once", batchCount)
			}
			if got.Continuation != nil {
				t.Fatalf("ordinary batch %d contained a continuation", batchCount)
			}
			visited = end
			batchCount++
			rolling = fmt.Sprintf("summary batch %d", batchCount)
			return rolling, nil
		},
		modelFunc: func(ctx context.Context, request []Message) (string, error) {
			events = append(events, "reply")
			want := []Message{{Role: "assistant", Content: summaryHistoryHeading + rolling}}
			for _, turn := range tail {
				want = append(want, Message{Role: "user", Content: turn.User}, Message{Role: "assistant", Content: turn.Assistant})
			}
			want = append(want, Message{Role: "user", Content: initialInput})
			batch, err := TakeFollowUps(ctx)
			if err != nil || !slices.Equal(request, want) || !slices.Equal(batch, []string{"follow-up"}) {
				t.Fatalf("rebuilt request = %+v", request)
			}
			return "answer", nil
		},
	}
	ctx := WithFollowUpSource(t.Context(), func() ([]string, error) {
		followUps++
		return []string{" follow-up "}, nil
	})
	ctx = WithCompactionObserver(ctx, func(progress CompactionProgress) {
		switch progress.Phase {
		case CompactionStarted:
			events = append(events, "start")
		case CompactionCompleted:
			events = append(events, "finish")
			if history.saves != 1 || history.state.ThroughID != wantThrough || history.state.Summary != rolling {
				t.Fatalf("completion before save or cursor on wrong turn: %+v", history.state)
			}
			var tailTokens int64
			for _, turn := range tail {
				tailTokens += estimateTurn(StoredTurn{Turn: turn})
			}
			before := estimateSummary(priorSummary) + tailTokens
			for _, turn := range prefix {
				before += estimateTurn(StoredTurn{Turn: turn.Turn})
			}
			want := CompactionResult{CompactionApplied, before, estimateSummary(rolling) + tailTokens}
			if progress.Result != want {
				t.Fatalf("progress result = %+v, want %+v", progress.Result, want)
			}
		}
	})
	reply, err := New(model, history, Key{}).Reply(ctx, initialInput)
	if err != nil || reply != "answer" || batchCount < 2 || visited != len(prefix) || !slices.Equal(events, []string{"start", "finish", "reply"}) {
		t.Fatalf("reply=%q err=%v batches=%d visited=%d events=%v", reply, err, batchCount, visited, events)
	}
	if got := history.turns[currentIndex].Turn; followUps != 1 || history.begins != 1 || history.finishes != 1 ||
		got != (Turn{User: initialInput + "\n\nfollow-up", Assistant: "answer"}) ||
		len(history.turns) != currentIndex+2 || history.turns[currentIndex+1].Turn != later {
		t.Fatalf("saved turn = %+v, follow-ups = %d, begins = %d, finishes = %d", got, followUps, history.begins, history.finishes)
	}
}

func TestCompactionTailStopsBeforeOversizedPair(t *testing.T) {
	history := &fakeHistory{}
	history.seed(Turn{User: "small but before the oversized pair"})
	history.seed(Turn{User: strings.Repeat("雪", compactionTailTokens)})
	history.seed(Turn{User: "newest", Assistant: "recent reply"})
	session := New(nil, history, Key{})
	lastID, tokens, err := session.compactionPrefix(t.Context(), history.state)
	if err != nil || lastID != history.turns[2].ID-1 || tokens != estimateTurn(history.turns[2]) {
		t.Fatalf("prefix ends at %d, tail tokens=%d, err=%v", lastID, tokens, err)
	}
}

func TestManualCompactionUsesOnlyNewRawTurns(t *testing.T) {
	history := &fakeHistory{}
	var want compactionTranscript
	var calls int
	model := summarizingModel{summarize: func(_ context.Context, transcript string) (string, error) {
		calls++
		got := decodeTranscript(t, transcript)
		if got.Continuation != nil || got.PreviousSummary != want.PreviousSummary || !slices.Equal(got.Turns, want.Turns) ||
			(want.PreviousSummary != "" && strings.Count(transcript, want.PreviousSummary) != 1) {
			t.Fatal("manual compaction summarized the wrong history")
		}
		return fmt.Sprintf("summary %d", calls), nil
	}}
	session := New(model, history, Key{})
	compact := func(turns ...Turn) {
		t.Helper()
		want = compactionTranscript{PreviousSummary: history.state.Summary}
		for _, turn := range turns {
			history.seed(turn)
			want.Turns = append(want.Turns, transcriptTurn{Turn: turn, Unfinished: turn.Assistant == ""})
		}
		result, err := session.Compact(t.Context())
		if err != nil || result.Outcome != CompactionApplied || result.AfterTokens >= result.BeforeTokens || history.state.ThroughID != history.state.LastID {
			t.Fatalf("manual result=%+v state=%+v err=%v", result, history.state, err)
		}
	}
	compact(Turn{User: strings.Repeat("first ", 80), Assistant: "first reply"})
	state := history.state
	ctx := WithCompactionObserver(t.Context(), func(CompactionProgress) { t.Fatal("progress for a summary-only context") })
	result, err := session.Compact(ctx)
	wantEmpty := CompactionResult{CompactionNoRawTurns, estimateSummary(state.Summary), estimateSummary(state.Summary)}
	if err != nil || result != wantEmpty || history.state != state || calls != 1 {
		t.Fatalf("manual no-op result=%+v state=%+v calls=%d err=%v", result, history.state, calls, err)
	}
	compact(Turn{User: strings.Repeat("second ", 60), Assistant: "second reply"}, Turn{User: "unfinished third"})
	if len(history.turns) != 3 || history.saves != 2 || calls != 2 || history.state.Summary != "summary 2" {
		t.Fatalf("manual calls=%d saves=%d state=%+v archive size=%d", calls, history.saves, history.state, len(history.turns))
	}
}

func TestReplyDoesNotProceedWhenCompactionCannotFit(t *testing.T) {
	const providerDetail = "private upstream response"
	providerErr := errors.New(providerDetail)
	readErr := errors.New("test context reload error")
	for _, tc := range []struct {
		name        string
		failReload  bool
		summaryErr  error
		wantErr     error
		wantCommits int
	}{
		{name: "provider fails", summaryErr: providerErr, wantErr: providerErr},
		{name: "reload fails after save", failReload: true, wantErr: readErr, wantCommits: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{}
			large := Turn{User: strings.Repeat("雪", contextTokenBudget+1), Assistant: "a reply"}
			history.seed(large)
			original := history.state
			if tc.failReload {
				history.beforeSave = func() { history.readErr = readErr }
			}
			calls := 0
			final := false
			var summarized strings.Builder
			model := summarizingModel{
				modelFunc: func(context.Context, []Message) (string, error) {
					t.Fatal("normal completion ran after a context failure")
					return "", nil
				},
				summarize: func(_ context.Context, transcript string) (string, error) {
					calls++
					got := decodeTranscript(t, transcript)
					if final || got.Continuation == nil || got.Continuation.Part != calls || len(got.Turns) != 1 {
						t.Fatal("compaction repeated or skipped part of the large turn")
					}
					final = got.Continuation.Final
					summarized.WriteString(got.Turns[0].User)
					return "short summary", tc.summaryErr
				},
			}
			reply, err := New(model, history, Key{}).Reply(t.Context(), "input")
			if reply != "" || !errors.Is(err, ErrCompaction) || !errors.Is(err, tc.wantErr) || strings.Contains(err.Error(), providerDetail) {
				t.Fatalf("reply=%q, error=%v", reply, err)
			}
			if errors.Is(err, ErrCompactionRebuild) != (tc.wantCommits != 0) {
				t.Fatalf("compaction rebuild category = %v for %d commits", err, tc.wantCommits)
			}
			if history.saves != tc.wantCommits || history.finishes != 0 || len(history.turns) != 2 ||
				history.turns[1].Turn != (Turn{User: "input"}) ||
				(tc.wantCommits == 0 && (history.state.ThroughID != original.ThroughID || history.state.Summary != original.Summary || calls != 1)) {
				t.Fatalf("calls=%d saves=%d finishes=%d state=%+v", calls, history.saves, history.finishes, history.state)
			}
			if tc.wantCommits != 0 && (calls < 2 || !final || summarized.String() != large.User) {
				t.Fatal("did not finish the original snapshot before checking the rebuilt history")
			}
		})
	}
}
