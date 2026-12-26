package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func followUpTestSource(ctx context.Context) (context.Context, chan<- string) {
	pending := make(chan string, 8)
	return conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
		var messages []conversation.UserInput
		for {
			select {
			case text := <-pending:
				messages = append(messages, conversation.UserInput{Text: text})
			default:
				return messages, nil
			}
		}
	}), pending
}

type followUpTestItem struct {
	Type, Role, Output string
	CallID             string `json:"call_id"`
	Content            []struct{ Type, Text string }
}

func followUpTestRequest(t *testing.T, r *http.Request, summary bool) []followUpTestItem {
	t.Helper()
	req := summaryTestRequest(t, r, summary)
	var input []followUpTestItem
	assert.NoError(t, json.Unmarshal(req["input"], &input), "decode input")
	return input
}

func checkFollowUpUsers(t *testing.T, input []followUpTestItem, texts ...string) {
	t.Helper()
	if len(input) != len(texts) {
		t.Errorf("input = %+v, want exactly the user messages %q", input, texts)
		return
	}
	for i, item := range input {
		if item.Type != "message" || item.Role != "user" || len(item.Content) != 1 || item.Content[0].Type != "input_text" || item.Content[0].Text != texts[i] {
			t.Errorf("input[%d] = %+v, want user message %q", i, item, texts[i])
		}
	}
}

func followUpTestAnswer(text string) map[string]any {
	return map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": text}}}
}

type followUpTestTool func(context.Context, string, string) string

func (followUpTestTool) Definitions() []tools.Definition {
	return []tools.Definition{{Name: "read_file", Parameters: json.RawMessage("{}")}}
}

func (f followUpTestTool) Execute(ctx context.Context, name, args string) string {
	return f(ctx, name, args)
}

func TestCodexFollowUpsPreservePlanAndFinal(t *testing.T) {
	ctx, add := followUpTestSource(t.Context())
	add <- "before first request"
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		input := followUpTestRequest(t, r, false)
		switch requests.Add(1) {
		case 1:
			checkFollowUpUsers(t, input, "test", "before first request")
			add <- "during inference"
			emitCompletion(w, functionCall("call_1", "read_file", `{"path":"report"}`))
		case 2:
			if assert.Len(t, input, 5) {
				assert.Equal(t, "function_call_output", input[3].Type)
				checkFollowUpUsers(t, input[4:], "during inference")
			}
			add <- "during final"
			emitCompletion(w, followUpTestAnswer("current answer"))
		default:
			t.Error("unexpected additional request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	executions := 0
	m.tools = followUpTestTool(func(_ context.Context, name, args string) string {
		executions++
		assert.Equal(t, "read_file", name)
		assert.Equal(t, `{"path":"report"}`, args)
		return "{}"
	})
	got, err := summaryTestComplete(ctx, m)
	assert.NoError(t, err)
	assert.Equal(t, "current answer", got)
	assert.Equal(t, 1, executions)
	assert.EqualValues(t, 2, requests.Load())
	left, err := conversationtest.TakeFollowUpTexts(ctx)
	assert.NoError(t, err)
	assert.Equal(t, []string{"during final"}, left)
}

func TestCodexFollowUpsAfterToolKeepOutputsBeforeMessages(t *testing.T) {
	ctx, add := followUpTestSource(t.Context())
	var requests atomic.Int32
	callIDs := []string{"first", "second", "third", "fourth"}
	outputs := []string{`{"content":"first result"}`, `{"content":"second result"}`, `{"content":"third result"}`, `{"content":"fourth result"}`}
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		input := followUpTestRequest(t, r, false)
		switch requests.Add(1) {
		case 1:
			checkFollowUpUsers(t, input, "test")
			var calls []map[string]any
			for _, id := range callIDs {
				calls = append(calls, functionCall(id, "read_file", fmt.Sprintf(`{"path":%q}`, id)))
			}
			emitCompletion(w, calls...)
		case 2:
			if len(input) != 11 {
				t.Errorf("wrong continuation: %+v", input)
			} else {
				checkFollowUpUsers(t, input[:1], "test")
				for i, id := range callIDs {
					if call := input[1+i]; call.Type != "function_call" || call.CallID != id {
						t.Errorf("call %d = %+v, want %q", i, call, id)
					}
					out := input[5+i]
					if out.Type != "function_call_output" || out.CallID != id {
						t.Errorf("output %d = %+v, want an envelope for %q", i, out, id)
					}
					assert.Equal(t, outputs[i], out.Output)
				}
				checkFollowUpUsers(t, input[9:], "during second tool", "one more detail")
			}
			emitCompletion(w, followUpTestAnswer("fresh final"))
		default:
			t.Error("unexpected additional request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	executions := 0
	m.tools = followUpTestTool(func(ctx context.Context, name, args string) string {
		i := executions
		executions++
		if i >= len(outputs) {
			t.Errorf("ran skipped tool: %s %s", name, args)
			return "{}"
		}
		if want := fmt.Sprintf(`{"path":%q}`, callIDs[i]); name != "read_file" || args != want {
			t.Errorf("tool %d = %s %s, want read_file %s", i, name, args, want)
		}
		if i == 1 {
			add <- "during second tool"
			add <- "one more detail"
			assert.NoError(t, ctx.Err(), "follow-up canceled the tool")
		}
		return outputs[i]
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "fresh final" || executions != len(outputs) || requests.Load() != 2 {
		t.Fatalf("completion = %q, %v; tools = %d, requests = %d", got, err, executions, requests.Load())
	}
}

func TestCodexFollowUpsAroundSummaryFallback(t *testing.T) {
	ctx, add := followUpTestSource(t.Context())
	ctx = conversation.WithReasoningSummarySink(ctx, func(text string) { t.Errorf("unexpected summary %q", text) })
	add <- "before first request"
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		input := followUpTestRequest(t, r, n == 1)
		switch n {
		case 1:
			checkFollowUpUsers(t, input, "test", "before first request")
			add <- "before fallback"
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if _, err := fmt.Fprint(w, `{"error":{"code":"unsupported_parameter","param":"reasoning.summary"}}`); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case 2:
			checkFollowUpUsers(t, input, "test", "before first request", "before fallback")
			add <- "during fallback"
			emitCompletion(w, followUpTestAnswer("fallback answer"))
		default:
			t.Error("unexpected additional request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "fallback answer" || requests.Load() != 2 {
		t.Fatalf("completion = %q, %v; requests = %d", got, err, requests.Load())
	}
}

type rejectingFollowUpStore struct {
	conversation.ContextStore
	reject func() error
}

func (s rejectingFollowUpStore) AddUserInputs(context.Context, conversation.Key, int64, []conversation.UserInput) error {
	return s.reject()
}

func TestCodexFollowUpWriteFailureStopsTurn(t *testing.T) {
	for _, tc := range []struct {
		checkpoint              string
		wantRequests, wantTools int32
		cancelDuringWrite       bool
	}{
		{checkpoint: "before request"},
		{checkpoint: "canceled during initial write", cancelDuringWrite: true},
		{checkpoint: "before continuation", wantRequests: 1, wantTools: 2},
	} {
		t.Run(tc.checkpoint, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, add := followUpTestSource(ctx)
			const supplement = "unsaved supplement"
			if tc.wantRequests == 0 {
				add <- supplement
			}
			var requests, executed atomic.Int32
			m := syntheticCodex(t, false, func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) > tc.wantRequests {
					t.Error("request after follow-up write failure")
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				checkFollowUpUsers(t, followUpTestRequest(t, r, false), "question")
				if tc.wantTools != 0 {
					emitCompletion(w, functionCall("first", "read_file", "{}"), functionCall("second", "read_file", "{}"))
				} else {
					add <- supplement
					emitCompletion(w, followUpTestAnswer("discard this answer"))
				}
			})
			m.reasoningEffort = ""
			m.tools = followUpTestTool(func(context.Context, string, string) string {
				if executed.Add(1) == 1 {
					add <- supplement
				}
				return "{}"
			})

			key := conversation.Key{ChatID: 40, ThreadID: 5}
			_, channels := storetest.Open(t, t.TempDir())
			store := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
			diskErr := errors.New("simulated follow-up write error")
			attempts := 0
			history := rejectingFollowUpStore{store, func() error {
				attempts++
				if tc.cancelDuringWrite {
					cancel()
				}
				return diskErr
			}}
			ctx = conversation.WithFollowUpObserver(ctx, func() { t.Error("announced an unsaved supplement") })
			reply, err := conversation.New(m, history, key).Reply(ctx, "question")
			if reply != "" || !errors.Is(err, conversation.ErrHistory) || !errors.Is(err, diskErr) {
				t.Fatalf("reply=%q, err=%v, want history write error", reply, err)
			}
			if requests.Load() != tc.wantRequests || executed.Load() != tc.wantTools || attempts != 1 {
				t.Fatalf("requests=%d, tools=%d, follow-up writes=%d", requests.Load(), executed.Load(), attempts)
			}
			rows, err := store.OldestTurns(t.Context(), key, 0, 10, 10)
			if err != nil || len(rows) != 1 || rows[0].Turn != (conversation.Turn{User: "question"}) {
				t.Fatalf("history=%+v, err=%v, want original unfinished input", rows, err)
			}
		})
	}
}
