package conversation

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type modelFunc func(context.Context, []Message) (string, error)

func (f modelFunc) Complete(ctx context.Context, messages []Message) (string, error) {
	return f(ctx, messages)
}

type fakeHistory struct {
	turns      []StoredTurn
	state      ContextState
	readErr    error
	beginErr   error
	finishErr  error
	readKey    Key
	writeKey   Key
	loads      int
	oldestRead int
	begins     int
	finishes   int
	saves      int
	beforeSave func()
}

func (h *fakeHistory) LoadContext(_ context.Context, key Key) (ContextState, error) {
	h.readKey = key
	h.loads++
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

func (h *fakeHistory) seed(turn Turn, state string) {
	// Use gapped IDs to model rows interleaved with other conversations.
	h.state.LastID += 2
	h.turns = append(h.turns, StoredTurn{ID: h.state.LastID, Turn: turn, State: state})
}

func (h *fakeHistory) BeginUserTurn(ctx context.Context, key Key, input UserInput, target string) (int64, error) {
	return h.BeginGroupImageTurn(ctx, key, input.Text, target, nil, "")
}

func (h *fakeHistory) BeginGroupImageTurn(_ context.Context, key Key, body, _ string, ids []string, group string) (int64, error) {
	h.writeKey = key
	h.begins++
	if h.beginErr != nil {
		return 0, h.beginErr
	}
	h.seed(Turn{User: body}, "running")
	turn := &h.turns[len(h.turns)-1]
	turn.ImageIDs, turn.ImageGroupID = ids, group
	return h.state.LastID, nil
}

func (h *fakeHistory) AddUserInputs(_ context.Context, _ Key, id int64, inputs []UserInput) error {
	turn, err := h.unfinishedTurn(id)
	if err != nil {
		return err
	}
	for _, input := range inputs {
		turn.User += "\n\n" + input.ModelText()
		turn.ImageIDs = append(turn.ImageIDs, input.ImageIDs...)
	}
	return nil
}

func (h *fakeHistory) appendRecordedInput(id int64, batch string) error {
	turn, err := h.unfinishedTurn(id)
	if err != nil {
		return err
	}
	turn.User += "\n\n" + batch
	return nil
}

func (h *fakeHistory) FinishTurn(_ context.Context, _ Key, id int64, answer string) error {
	h.finishes++
	if h.finishErr != nil {
		return h.finishErr
	}
	turn, err := h.unfinishedTurn(id)
	if err != nil {
		return err
	}
	turn.Assistant, turn.State = answer, "answered"
	return nil
}

func (h *fakeHistory) FinishSilentTurn(_ context.Context, _ Key, id int64) error {
	h.finishes++
	if h.finishErr != nil {
		return h.finishErr
	}
	turn, err := h.unfinishedTurn(id)
	if err == nil {
		turn.State = "silent"
	}
	return err
}

func (h *fakeHistory) FinalizeUnfinishedEpochTurn(_ context.Context, _ Key, id int64) error {
	turn, err := h.unfinishedTurn(id)
	if err == nil {
		turn.State = "unfinished"
	}
	return err
}

func (h *fakeHistory) SaveToolRound(context.Context, Key, int64, string, []ToolCall) (int64, error) {
	return 0, errors.New("unexpected tool round")
}

func (h *fakeHistory) SaveToolResultImages(context.Context, Key, int64, int64, int, string, []string) error {
	return errors.New("unexpected tool result")
}

func (h *fakeHistory) unfinishedTurn(id int64) (*StoredTurn, error) {
	for i := range h.turns {
		if h.turns[i].ID == id && h.turns[i].State == "running" {
			return &h.turns[i], nil
		}
	}
	return nil, fmt.Errorf("no unfinished turn with ID %d", id)
}

func TestActiveHistoryAndFailedTurn(t *testing.T) {
	const turnCount = 2*historyPageSize + 3
	key := Key{ChatID: -1001234567890, ThreadID: 42}
	history := &fakeHistory{}
	var request []Message
	session := New(modelFunc(func(_ context.Context, got []Message) (string, error) {
		request = got
		input := got[len(got)-1].Content
		if row := history.turns[len(history.turns)-1]; row.Turn != (Turn{User: input}) {
			t.Fatalf("input was not saved before inference: %+v", row)
		}
		switch input {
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
	if history.finishes != turnCount || len(history.turns) != turnCount+2 {
		t.Fatalf("finish attempts=%d turns=%d", history.finishes, len(history.turns))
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
	want = append(want, Message{Role: "user", Content: unfinishedHistoryHeading + `"fail"`},
		Message{Role: "user", Content: unfinishedHistoryHeading + `"empty"`}, Message{Role: "user", Content: "next"})
	require.Equal(t, want, request, "model context = %+v, want %+v", request, want)
	if got := history.turns[len(history.turns)-1].Turn; got != (Turn{User: "next", Assistant: "answer"}) {
		t.Fatalf("last stored turn = %+v", got)
	}
}

func TestHistoryFailures(t *testing.T) {
	diskErr := errors.New("test storage failure")
	for _, tc := range []struct {
		name                      string
		beginErr, readErr         error
		finishErr                 error
		silent                    bool
		wantLoads, wantModel      int
		wantFinishes, wantHistory int
	}{
		{name: "begin", beginErr: diskErr},
		{name: "read", readErr: diskErr, wantLoads: 1, wantHistory: 1},
		{name: "finish", finishErr: diskErr, wantLoads: 1, wantModel: 1, wantFinishes: 1, wantHistory: 1},
		{name: "finish silent", silent: true, finishErr: diskErr, wantLoads: 1, wantModel: 1, wantFinishes: 1, wantHistory: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{beginErr: tc.beginErr, readErr: tc.readErr, finishErr: tc.finishErr}
			modelCalls := 0
			session := New(modelFunc(func(context.Context, []Message) (string, error) {
				modelCalls++
				return "answer", nil
			}), history, Key{ChatID: -1001234567890, ThreadID: 42})
			ctx := WithSilentCompletion(t.Context(), func() bool { return tc.silent })
			got, err := session.Reply(ctx, "question")
			if got != "" || !errors.Is(err, ErrHistory) || !errors.Is(err, diskErr) {
				t.Fatalf("reply=%q err=%v, want empty reply and ErrHistory", got, err)
			}
			if history.begins != 1 || history.loads != tc.wantLoads || modelCalls != tc.wantModel ||
				history.finishes != tc.wantFinishes || len(history.turns) != tc.wantHistory {
				t.Fatalf("begin attempts=%d loads=%d model calls=%d finish attempts=%d turns=%d",
					history.begins, history.loads, modelCalls, history.finishes, len(history.turns))
			}
			if tc.wantHistory != 0 {
				require.Equal(t, Turn{User: "question"}, history.turns[0].Turn)
				require.Equal(t, "unfinished", history.turns[0].State)
			}
		})
	}
}

func TestStoredTurnUnfinishedUsesPersistedState(t *testing.T) {
	for _, state := range []string{"running", "unfinished", "answered", "silent"} {
		for _, answer := range []string{"", "recorded text"} {
			turn := StoredTurn{Assistant: answer, State: state}
			require.Equal(t, state == "running" || state == "unfinished", turn.Unfinished(), state)
		}
	}
}

func TestFullFinalReplyIsSaved(t *testing.T) {
	text := strings.Repeat("表格行 😀\n", 5000) + "\n完整的末项"
	history := &fakeHistory{}
	session := New(modelFunc(func(context.Context, []Message) (string, error) { return text, nil }), history, Key{ChatID: 42})
	got, err := session.Reply(t.Context(), "fixture")
	if err != nil || got != text || len(history.turns) != 1 || history.turns[0].Assistant != text {
		t.Fatal("full reply was not both returned and saved", err)
	}
}
