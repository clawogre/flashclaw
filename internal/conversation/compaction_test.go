package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/texttokens"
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
	var got compactionTranscript
	decoder := json.NewDecoder(strings.NewReader(transcript))
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(&got), "decode transcript")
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
			estimate := historyEstimator{}
			budget := contextTokenBudget - estimate.message(question) - estimate.message(past.Assistant) - messageFramingTokens
			past.User = strings.Repeat("雪", int(budget)+tc.extra)
			require.Equal(t, budget+int64(tc.extra)+messageFramingTokens, estimate.message(past.User))
			history.seed(past)
			var calls int
			model := summarizingModel{
				modelFunc: func(_ context.Context, messages []Message) (string, error) {
					if (calls == 1) != tc.summarize {
						t.Fatalf("normal completion started after %d summary requests", calls)
					}
					want := []Message{{Role: "user", Content: past.User}, {Role: "assistant", Content: past.Assistant}, {Role: "user", Content: question}}
					if tc.summarize {
						want = []Message{{Role: "assistant", Content: summaryHistoryHeading + "short summary"}, {Role: "user", Content: question}}
					}
					if !reflect.DeepEqual(messages, want) {
						t.Fatal("unexpected request after budget check")
					}
					return "reply", nil
				},
				summarize: func(_ context.Context, transcript string) (string, error) {
					calls++
					got := decodeTranscript(t, transcript)
					if calls != 1 || got.PreviousSummary != "" || !reflect.DeepEqual(got.Turns, []transcriptTurn{{Turn: past}}) {
						t.Fatal("large turn did not arrive intact in a single request")
					}
					return "short summary", nil
				},
			}
			if _, err := New(model, history, Key{}).Reply(t.Context(), question); err != nil {
				t.Fatal(err)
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
	want := (historyEstimator{}).message(unfinishedHistoryHeading, `"\u0000雪\n\""`)
	if got := (historyEstimator{}).turn(StoredTurn{Turn: turn}); got != want {
		t.Fatalf("unfinished estimate = %d, want %d", got, want)
	}
}

func TestReplyAutoCompactsOnceAndRebuilds(t *testing.T) {
	const priorSummary = "summary from a prior compaction"
	newSummary := strings.Repeat("雪", 32_001)
	tokens, ok := texttokens.Count(nil, newSummary)
	require.True(t, ok)
	require.EqualValues(t, 32_001, tokens)
	const initialInput = "initial input"
	history := &fakeHistory{}
	history.seed(Turn{User: "archived question", Assistant: "archived reply"})
	history.state.ThroughID, history.state.Summary = history.state.LastID, priorSummary
	var prefix []transcriptTurn
	for i := range 112 {
		turn := Turn{User: fmt.Sprintf("turn %d %s", i, strings.Repeat("雪", 970)), Assistant: strings.Repeat("雪", 970)}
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
	var startedBefore int64
	var calls, followUps int
	model := summarizingModel{
		summarize: func(_ context.Context, transcript string) (string, error) {
			calls++
			if len(events) == 0 || events[0] != "start" || history.saves != 0 || history.state.ThroughID != snapshot.ThroughID ||
				history.state.Summary != snapshot.Summary || followUps != 0 {
				t.Fatal("compaction advanced state or consumed follow-ups during summarization")
			}
			if len(history.turns) != currentIndex+1 || history.turns[currentIndex].Turn != (Turn{User: initialInput}) {
				t.Fatal("current input was not saved before compaction")
			}
			got := decodeTranscript(t, transcript)
			if calls != 1 || !reflect.DeepEqual(got.Turns, prefix) {
				t.Fatalf("summary request %d contained %d raw turns, want %d in order", calls, len(got.Turns), len(prefix))
			}
			if got.PreviousSummary != priorSummary || strings.Count(transcript, priorSummary) != 1 {
				t.Fatal("summary request did not include the previous summary exactly once")
			}
			return newSummary, nil
		},
		modelFunc: func(ctx context.Context, request []Message) (string, error) {
			events = append(events, "reply")
			want := []Message{{Role: "assistant", Content: summaryHistoryHeading + newSummary}}
			for _, turn := range tail {
				want = append(want, Message{Role: "user", Content: turn.User}, Message{Role: "assistant", Content: turn.Assistant})
			}
			want = append(want, Message{Role: "user", Content: initialInput})
			batch, err := TakeFollowUps(ctx)
			if err != nil || !reflect.DeepEqual(request, want) || !slices.Equal(batch, []string{"follow-up"}) {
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
			startedBefore = progress.Result.BeforeTokens
			events = append(events, "start")
		case CompactionCompleted:
			events = append(events, "finish")
			if history.saves != 1 || history.state.ThroughID != wantThrough || history.state.Summary != newSummary {
				t.Fatalf("completion before save or cursor on wrong turn: %+v", history.state)
			}
			var tailTokens int64
			for _, turn := range tail {
				tailTokens += (historyEstimator{}).turn(StoredTurn{Turn: turn})
			}
			before := (historyEstimator{}).summary(priorSummary) + tailTokens
			for _, turn := range prefix {
				before += (historyEstimator{}).turn(StoredTurn{Turn: turn.Turn})
			}
			want := CompactionResult{CompactionApplied, before, (historyEstimator{}).summary(newSummary) + tailTokens}
			if progress.Result != want || startedBefore != before {
				t.Fatalf("progress result = %+v, want %+v", progress.Result, want)
			}
		}
	})
	reply, err := New(model, history, Key{}).Reply(ctx, initialInput)
	if err != nil || reply != "answer" || calls != 1 || !slices.Equal(events, []string{"start", "finish", "reply"}) {
		t.Fatalf("reply=%q err=%v calls=%d events=%v", reply, err, calls, events)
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
	lastID, tokens, err := session.compactionPrefix(t.Context(), history.state, historyEstimator{})
	if err != nil || lastID != history.turns[2].ID-1 || tokens != (historyEstimator{}).turn(history.turns[2]) {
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
		if got.PreviousSummary != want.PreviousSummary || !reflect.DeepEqual(got.Turns, want.Turns) ||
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
	wantEmpty := CompactionResult{CompactionNoRawTurns, (historyEstimator{}).summary(state.Summary), (historyEstimator{}).summary(state.Summary)}
	if err != nil || result != wantEmpty || history.state != state || calls != 1 {
		t.Fatalf("manual no-op result=%+v state=%+v calls=%d err=%v", result, history.state, calls, err)
	}
	compact(Turn{User: strings.Repeat("second ", 60), Assistant: "second reply"}, Turn{User: "unfinished third"})
	if len(history.turns) != 3 || history.saves != 2 || calls != 2 || history.state.Summary != "summary 2" {
		t.Fatalf("manual calls=%d saves=%d state=%+v archive size=%d", calls, history.saves, history.state, len(history.turns))
	}
}

func TestManualCompactionSendsLargeTranscriptIntact(t *testing.T) {
	history := &fakeHistory{}
	history.seed(Turn{User: "already archived", Assistant: "old answer"})
	prior := "prior summary " + strings.Repeat("\x00", 16_100)
	history.state.ThroughID, history.state.Summary = history.state.LastID, prior
	want := []transcriptTurn{
		{User: "preceding question", Assistant: "preceding answer"},
		{User: strings.Repeat("<file>用户🙂\x00\n", 27_000), Assistant: strings.Repeat("رد雪🦊\\\t", 1_000)},
		{User: "last unfinished question", Unfinished: true},
	}
	for _, turn := range want {
		history.seed(turn.Turn)
	}
	snapshot := history.state
	summary := strings.Repeat("雪", 32_001)
	var calls int
	model := summarizingModel{summarize: func(_ context.Context, transcript string) (string, error) {
		calls++
		got := decodeTranscript(t, transcript)
		if calls != 1 || history.state != snapshot || got.PreviousSummary != prior || !reflect.DeepEqual(got.Turns, want) {
			t.Fatal("manual compaction did not send the full active snapshot before saving")
		}
		return summary, nil
	}}
	result, err := New(model, history, Key{}).Compact(t.Context())
	if err != nil || result.Outcome != CompactionApplied || calls != 1 || history.saves != 1 ||
		history.state.ThroughID != snapshot.LastID || history.state.Summary != summary || len(history.turns) != len(want)+1 {
		t.Fatalf("manual result=%+v calls=%d saves=%d err=%v", result, calls, history.saves, err)
	}
}

func TestReplyDoesNotProceedWhenCompactionCannotFit(t *testing.T) {
	const providerDetail = "synthetic provider rejected the summary"
	providerErr := errors.New(providerDetail)
	overflowErr := fmt.Errorf("%w: %s", ErrCompactionInputTooLarge, providerDetail)
	readErr := errors.New("test context reload error")
	for _, tc := range []struct {
		name         string
		failReload   bool
		largeHandoff bool
		summaryErr   error
		wantErr      error
		wantCommits  int
	}{
		{name: "provider fails", summaryErr: providerErr, wantErr: providerErr},
		{name: "backend rejects the context", summaryErr: overflowErr, wantErr: ErrCompactionInputTooLarge},
		{name: "reload fails after save", failReload: true, wantErr: readErr, wantCommits: 1},
		{name: "saved summary still exceeds the active budget", largeHandoff: true, wantErr: errContextOverBudget, wantCommits: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{}
			large := Turn{User: strings.Repeat("雪", contextTokenBudget+1), Assistant: "a reply"}
			summary := "short summary"
			if tc.largeHandoff {
				summary = strings.Repeat("雪", contextTokenBudget)
				large.User += strings.Repeat("雪", 1_000)
			}
			history.seed(large)
			original := history.state
			if tc.failReload {
				history.beforeSave = func() { history.readErr = readErr }
			}
			calls := 0
			model := summarizingModel{
				modelFunc: func(context.Context, []Message) (string, error) {
					t.Fatal("normal completion ran after a context failure")
					return "", nil
				},
				summarize: func(_ context.Context, transcript string) (string, error) {
					calls++
					got := decodeTranscript(t, transcript)
					if calls != 1 || !reflect.DeepEqual(got.Turns, []transcriptTurn{{Turn: large}}) {
						t.Fatal("compaction did not submit the large turn intact in one request")
					}
					return summary, tc.summaryErr
				},
			}
			reply, err := New(model, history, Key{}).Reply(t.Context(), "input")
			wantDetail := providerDetail
			if tc.wantCommits != 0 {
				wantDetail = tc.wantErr.Error()
			}
			if reply != "" || !errors.Is(err, ErrCompaction) || !errors.Is(err, tc.wantErr) || !strings.Contains(err.Error(), wantDetail) {
				t.Fatalf("reply=%q, error=%v", reply, err)
			}
			if errors.Is(err, ErrCompactionRebuild) != (tc.wantCommits != 0) {
				t.Fatalf("compaction rebuild category = %v for %d commits", err, tc.wantCommits)
			}
			if calls != 1 || history.saves != tc.wantCommits || history.finishes != 0 || len(history.turns) != 2 ||
				history.turns[1].Turn != (Turn{User: "input"}) ||
				(tc.wantCommits == 0 && (history.state.ThroughID != original.ThroughID || history.state.Summary != original.Summary)) ||
				(tc.wantCommits != 0 && (history.state.ThroughID != original.LastID || history.state.Summary != summary)) {
				t.Fatalf("calls=%d saves=%d finishes=%d state=%+v", calls, history.saves, history.finishes, history.state)
			}
		})
	}
}

type compactionImageModel struct {
	summarizingModel
	summarizeImages func(context.Context, string, []string) (string, error)
}

func (m compactionImageModel) SummarizeWithImages(ctx context.Context, transcript string, ids []string) (string, error) {
	return m.summarizeImages(ctx, transcript, ids)
}

func TestCompactCaptionlessImageWithoutTextSavings(t *testing.T) {
	id := strings.Repeat("a", 40) + ".png"
	ref := "image://" + id
	summary := "The user shared " + ref + ", showing a blue notebook beside a lamp."
	history := &fakeHistory{}
	history.seed(Turn{Assistant: "A notebook."})
	history.turns[0].ImageIDs = []string{id}
	model := compactionImageModel{
		summarize: func(context.Context, string) (string, error) {
			t.Fatal("image compaction fell back to text")
			return "", nil
		},
		summarizeImages: func(_ context.Context, transcript string, ids []string) (string, error) {
			if got := decodeTranscript(t, transcript); len(got.Turns) != 1 || got.Turns[0].User != "" || !slices.Equal(got.Turns[0].ImageIDs, []string{id}) || !slices.Equal(ids, []string{id}) {
				t.Fatal("captionless image lost its typed reference")
			}
			return summary, nil
		},
	}
	result, err := New(model, history, Key{}).Compact(t.Context())
	if err != nil || result.Outcome != CompactionApplied || result.AfterTokens < result.BeforeTokens {
		t.Fatalf("expected compaction without text savings, got %+v, %v", result, err)
	}
	if history.saves != 1 || history.state.ThroughID != history.state.LastID || history.state.Summary != summary {
		t.Fatal("compaction did not save the image reference and advance the checkpoint")
	}
}
