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

	"flashclaw/internal/texttokens"
)

const contextTokenBudget = texttokens.DefaultChatBudget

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
			history.seed(past, "answered")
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
	if got := (historyEstimator{}).turn(StoredTurn{Turn: turn, State: "unfinished"}); got != want {
		t.Fatalf("unfinished estimate = %d, want %d", got, want)
	}
}

func TestReplyAutoCompactsOnceAndRebuilds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tokens int64
	}{
		{"98k followed by a whole 8k turn", 98_000},
		{"exactly 100k followed by another turn", 100_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testReplyAutoCompactsOnceAndRebuilds(t, tc.tokens)
		})
	}
}

func testReplyAutoCompactsOnceAndRebuilds(t *testing.T, firstPageTokens int64) {
	t.Helper()
	estimate := historyEstimator{count: func(string) (int64, bool) { return 0, false }}
	priorSummary := strings.Repeat("旧", 5_000-int(estimate.summary("旧"))+1)
	require.EqualValues(t, 5_000, estimate.summary(priorSummary))
	newSummary := strings.Repeat("雪", 32_001)
	tokens, ok := texttokens.Count(nil, newSummary)
	require.True(t, ok)
	require.EqualValues(t, 32_001, tokens)
	const initialInput = "initial input"
	history := &fakeHistory{}
	history.seed(Turn{User: "archived question", Assistant: "archived reply"}, "answered")
	history.state.ThroughID, history.state.Summary = history.state.LastID, priorSummary
	var prefix []transcriptTurn
	var pageTokens int64
	for i := range historyPageSize {
		turn := Turn{User: fmt.Sprintf("turn %d ", i), Assistant: "historical answer"}
		state := "answered"
		if i == 0 {
			turn.Assistant, state = "", "unfinished"
		}
		size := int64(3_000)
		if i == historyPageSize-1 {
			size = firstPageTokens - pageTokens
		}
		turn.User += strings.Repeat("雪", int(size-estimate.turn(StoredTurn{Turn: turn, State: state})))
		history.seed(turn, state)
		pageTokens += estimate.turn(history.turns[len(history.turns)-1])
		prefix = append(prefix, transcriptTurn{Turn: turn, Unfinished: i == 0})
	}
	require.Equal(t, firstPageTokens, pageTokens)

	initial := strings.Repeat("初", 1_900)
	followUp := strings.Repeat("続", 2_000)
	result := strings.Repeat("果", 2_000)
	crossing := Turn{User: initial + "\n\n" + followUp, Assistant: "final answer "}
	round := StoredToolRound{
		InputBytes: len(initial),
		Text:       "tool call text",
		Calls: []RecordedToolCall{{
			ID: "fixture", Name: "fixture_tool", Arguments: "{}",
			Result: &result,
		}},
	}
	crossing.Assistant += strings.Repeat("答", int(8_000-estimate.turn(StoredTurn{Turn: crossing, ToolRounds: []StoredToolRound{round}})))
	history.seed(crossing, "answered")
	crossingRow := &history.turns[len(history.turns)-1]
	crossingRow.ToolRounds = []StoredToolRound{round}
	crossingTokens := estimate.turn(*crossingRow)
	require.EqualValues(t, 8_000, crossingTokens)
	wantThrough := crossingRow.ID

	var suffix []Turn
	for i := range 6 {
		turn := Turn{User: fmt.Sprintf("recent %d ", i) + strings.Repeat("雪", 17_000), Assistant: fmt.Sprintf("verbatim reply %d", i)}
		history.seed(turn, "answered")
		suffix = append(suffix, turn)
	}
	snapshot := history.state
	currentIndex := len(history.turns)
	// Simulate a same-key insert that bypasses the serial session. The new
	// row is ordered after the current input and belongs to a later snapshot.
	later := Turn{User: "arrived after the current input", Assistant: "still raw"}
	history.beforeSave = func() { history.seed(later, "answered") }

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
			require.Equal(t, 1, calls)
			require.Len(t, got.Turns, len(prefix)+1)
			require.Equal(t, prefix, got.Turns[:len(prefix)])
			last := got.Turns[len(prefix)]
			require.Equal(t, Turn{User: initial, Assistant: crossing.Assistant}, last.Turn)
			require.False(t, last.Unfinished)
			var toolHistory []Message
			require.NoError(t, json.Unmarshal([]byte(last.ToolHistory), &toolHistory))
			require.Equal(t, []Message{
				{Role: "assistant", Content: round.Text, ToolRound: &round.ToolRound},
				{Role: "user", Content: followUp},
			}, toolHistory)
			require.Equal(t, priorSummary, got.PreviousSummary)
			require.Equal(t, 1, strings.Count(transcript, priorSummary))
			return newSummary, nil
		},
		modelFunc: func(ctx context.Context, request []Message) (string, error) {
			events = append(events, "reply")
			want := []Message{{Role: "assistant", Content: summaryHistoryHeading + newSummary}}
			for _, turn := range suffix {
				want = append(want, Message{Role: "user", Content: turn.User}, Message{Role: "assistant", Content: turn.Assistant})
			}
			want = append(want, Message{Role: "user", Content: initialInput})
			batch, err := takeTextFollowUps(ctx)
			if err != nil || !reflect.DeepEqual(request, want) || !slices.Equal(batch, []string{"follow-up"}) {
				t.Fatalf("rebuilt request = %+v", request)
			}
			return "answer", nil
		},
	}
	ctx := WithUserInputFollowUpSource(t.Context(), func() ([]UserInput, error) {
		followUps++
		return []UserInput{{Text: " follow-up "}}, nil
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
			var suffixTokens int64
			for _, turn := range suffix {
				suffixTokens += estimate.turn(StoredTurn{Turn: turn})
			}
			before := estimate.summary(priorSummary) + suffixTokens + firstPageTokens + crossingTokens
			want := CompactionResult{CompactionApplied, before, estimate.summary(newSummary) + suffixTokens}
			if progress.Result != want || startedBefore != before {
				t.Fatalf("progress result = %+v, want %+v", progress.Result, want)
			}
		}
	})
	reply, err := New(countedSummaryFixture{model, estimate.count}, history, Key{ChatID: 42, ThreadID: 7}).Reply(ctx, initialInput)
	if err != nil || reply != "answer" || calls != 1 || !slices.Equal(events, []string{"start", "finish", "reply"}) {
		t.Fatalf("reply=%q err=%v calls=%d events=%v", reply, err, calls, events)
	}
	if got := history.turns[currentIndex].Turn; followUps != 1 || history.begins != 1 || history.finishes != 1 ||
		got != (Turn{User: initialInput + "\n\nfollow-up", Assistant: "answer"}) ||
		len(history.turns) != currentIndex+2 || history.turns[currentIndex+1].Turn != later {
		t.Fatalf("saved turn = %+v, follow-ups = %d, begins = %d, finishes = %d", got, followUps, history.begins, history.finishes)
	}
}

func TestReplyLocalCompactionWithoutCrossingPrefix(t *testing.T) {
	const current = "current input"
	for _, tc := range []struct {
		name      string
		rawTokens int64
		wantErr   error
	}{
		{name: "no raw turns", wantErr: errContextOverBudget},
		{name: "90k raw history", rawTokens: 90_000, wantErr: errCompactionPrefixTooSmall},
		{name: "100k raw history", rawTokens: 100_000, wantErr: errCompactionPrefixTooSmall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			estimate := historyEstimator{count: func(string) (int64, bool) { return 0, false }}
			history := &fakeHistory{}
			history.seed(Turn{User: "archived input", Assistant: "archived answer"}, "answered")
			history.state.ThroughID = history.state.LastID
			history.state.Summary = strings.Repeat("旧", contextTokenBudget)
			if tc.rawTokens != 0 {
				turn := Turn{Assistant: "old answer"}
				turn.User = strings.Repeat("雪", int(tc.rawTokens-estimate.message(turn.Assistant)-messageFramingTokens))
				history.seed(turn, "answered")
				require.Equal(t, tc.rawTokens, estimate.turn(history.turns[len(history.turns)-1]))
			}
			original := history.state
			model := summarizingModel{
				modelFunc: func(context.Context, []Message) (string, error) {
					t.Fatal("normal completion ran")
					return "", nil
				},
				summarize: func(context.Context, string) (string, error) {
					t.Fatal("summarization ran")
					return "", nil
				},
			}
			_, err := New(countedSummaryFixture{model, estimate.count}, history, Key{}).Reply(t.Context(), current)
			require.ErrorIs(t, err, ErrCompaction)
			require.ErrorIs(t, err, tc.wantErr)
			require.Zero(t, history.saves)
			require.Zero(t, history.finishes)
			require.Equal(t, original.ThroughID, history.state.ThroughID)
			require.Equal(t, original.Summary, history.state.Summary)
			require.Equal(t, Turn{User: current}, history.turns[len(history.turns)-1].Turn)
		})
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
	compact := func(turns ...StoredTurn) {
		t.Helper()
		want = compactionTranscript{PreviousSummary: history.state.Summary}
		for _, turn := range turns {
			history.seed(turn.Turn, turn.State)
			want.Turns = append(want.Turns, transcriptTurn{Turn: turn.Turn, Unfinished: turn.State == "unfinished"})
		}
		result, err := session.Compact(t.Context())
		if err != nil || result.Outcome != CompactionApplied || result.AfterTokens >= result.BeforeTokens || history.state.ThroughID != history.state.LastID {
			t.Fatalf("manual result=%+v state=%+v err=%v", result, history.state, err)
		}
	}
	compact(StoredTurn{User: strings.Repeat("first ", 80), Assistant: "first reply", State: "answered"})
	state := history.state
	ctx := WithCompactionObserver(t.Context(), func(CompactionProgress) { t.Fatal("progress for a summary-only context") })
	result, err := session.Compact(ctx)
	wantEmpty := CompactionResult{CompactionNoRawTurns, (historyEstimator{}).summary(state.Summary), (historyEstimator{}).summary(state.Summary)}
	if err != nil || result != wantEmpty || history.state != state || calls != 1 {
		t.Fatalf("manual no-op result=%+v state=%+v calls=%d err=%v", result, history.state, calls, err)
	}
	compact(StoredTurn{User: strings.Repeat("second ", 60), Assistant: "second reply", State: "answered"}, StoredTurn{User: "unfinished third", State: "unfinished"})
	if len(history.turns) != 3 || history.saves != 2 || calls != 2 || history.state.Summary != "summary 2" {
		t.Fatalf("manual calls=%d saves=%d state=%+v archive size=%d", calls, history.saves, history.state, len(history.turns))
	}
}

func TestManualCompactionSendsLargeTranscriptIntact(t *testing.T) {
	history := &fakeHistory{}
	history.seed(Turn{User: "already archived", Assistant: "old answer"}, "answered")
	prior := "prior summary " + strings.Repeat("\x00", 16_100)
	history.state.ThroughID, history.state.Summary = history.state.LastID, prior
	want := []transcriptTurn{
		{User: "preceding question", Assistant: "preceding answer"},
		{User: strings.Repeat("<file>用户🙂\x00\n", 27_000), Assistant: strings.Repeat("رد雪🦊\\\t", 1_000)},
		{User: "last unfinished question", Unfinished: true},
	}
	for _, turn := range want {
		state := "answered"
		if turn.Unfinished {
			state = "unfinished"
		}
		history.seed(turn.Turn, state)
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
			estimate := historyEstimator{count: func(string) (int64, bool) { return 0, false }}
			large := Turn{User: strings.Repeat("雪", contextTokenBudget+1), Assistant: "a reply"}
			summary := "short summary"
			if tc.largeHandoff {
				large.User = strings.Repeat("雪", 111_000)
			}
			history.seed(large, "answered")
			wantThrough := history.state.LastID
			if tc.largeHandoff {
				history.seed(Turn{User: strings.Repeat("雪", 95_000), Assistant: "verbatim suffix"}, "answered")
				suffixTokens := estimate.turn(history.turns[1])
				summary = strings.Repeat("雪", int(205_000-suffixTokens-estimate.message("input")-estimate.summary("雪")+1))
				require.EqualValues(t, 205_000, estimate.summary(summary)+suffixTokens+estimate.message("input"))
			}
			currentIndex := len(history.turns)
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
			reply, err := New(countedSummaryFixture{model, estimate.count}, history, Key{}).Reply(t.Context(), "input")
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
			if calls != 1 || history.saves != tc.wantCommits || history.finishes != 0 || len(history.turns) != currentIndex+1 ||
				history.turns[currentIndex].Turn != (Turn{User: "input"}) ||
				(tc.wantCommits == 0 && (history.state.ThroughID != original.ThroughID || history.state.Summary != original.Summary)) ||
				(tc.wantCommits != 0 && (history.state.ThroughID != wantThrough || history.state.Summary != summary)) {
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
	history.seed(Turn{Assistant: "A notebook."}, "answered")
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

type budgetedSummaryFixture struct {
	countedSummaryFixture
}

func (budgetedSummaryFixture) ChatTokenBudget() int64 { return 400_000 }

func TestConfiguredChatBudgetKeepsWholeTurnsPastHalf(t *testing.T) {
	const question = "current"
	turns := []Turn{
		{User: "first", Assistant: "first answer"},
		{User: "crossing", Assistant: "crossing answer"},
		{User: "retained", Assistant: "retained answer"},
	}
	// Include message framing so the first turn is exactly half the budget.
	for _, extra := range []int64{0, 1} {
		t.Run(fmt.Sprintf("extra=%d", extra), func(t *testing.T) {
			history := &fakeHistory{}
			for _, turn := range turns {
				history.seed(turn, "answered")
			}
			calls := 0
			model := budgetedSummaryFixture{countedSummaryFixture{
				count: func(text string) (int64, bool) {
					switch text {
					case "first":
						return 200_000 - 2*messageFramingTokens, true
					case "retained":
						return 200_000 - 5*messageFramingTokens + extra, true
					default:
						return 0, true
					}
				},
				summarize: func(_ context.Context, input string) (string, error) {
					calls++
					got := decodeTranscript(t, input)
					require.Equal(t, []transcriptTurn{{Turn: turns[0]}, {Turn: turns[1]}}, got.Turns)
					return "summary", nil
				},
				modelFunc: func(_ context.Context, messages []Message) (string, error) {
					require.EqualValues(t, extra, calls)
					if extra == 0 {
						require.Len(t, messages, 7)
						require.Equal(t, "first", messages[0].Content)
					} else {
						require.Len(t, messages, 4)
						require.Equal(t, summaryHistoryHeading+"summary", messages[0].Content)
						require.Equal(t, "retained", messages[1].Content)
					}
					return "reply", nil
				},
			}}
			reply, err := New(model, history, Key{}).Reply(t.Context(), question)
			require.NoError(t, err)
			require.Equal(t, "reply", reply)
			require.EqualValues(t, extra, calls)
		})
	}
}
