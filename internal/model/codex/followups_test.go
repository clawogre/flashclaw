package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func followUpTestSource(ctx context.Context) (context.Context, chan<- string) {
	pending := make(chan string, 8)
	return conversation.WithFollowUpSource(ctx, func() ([]string, error) {
		var messages []string
		for {
			select {
			case text := <-pending:
				messages = append(messages, text)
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
	if err := json.Unmarshal(req["input"], &input); err != nil {
		t.Errorf("decode input: %v", err)
	}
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

func TestCodexFollowUpsDiscardStalePlanAndFinal(t *testing.T) {
	const liveBatches = 2
	ctx, add := followUpTestSource(t.Context())
	add <- "before first request"
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		input := followUpTestRequest(t, r, false)
		n := int(requests.Add(1))
		switch {
		case n == 1:
			checkFollowUpUsers(t, input, "test", "before first request")
			add <- "during stale tool plan"
			emitCompletion(w, followUpTestAnswer("stale plan"), functionCall("round_0", "read_file", `{"path":"stale"}`))
		case n == 2:
			checkFollowUpUsers(t, input, "test", "before first request", "during stale tool plan")
			add <- "during stale final"
			emitCompletion(w, followUpTestAnswer("stale final"))
		case n <= liveBatches+2:
			if n == 3 {
				checkFollowUpUsers(t, input, "test", "before first request", "during stale tool plan", "during stale final")
			}
			// The first live plan can reuse the ID of the discarded call.
			emitCompletion(w, functionCall(fmt.Sprintf("round_%d", n-3), "read_file", `{"path":"fresh"}`))
		case n == liveBatches+3:
			emitCompletion(w, followUpTestAnswer("fresh final"))
		default:
			t.Error("unexpected additional request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	executions := 0
	m.tools = followUpTestTool(func(_ context.Context, name, args string) string {
		executions++
		if name != "read_file" || args != `{"path":"fresh"}` {
			t.Errorf("unexpected tool execution: %s %s", name, args)
		}
		return "{}"
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "fresh final" || executions != liveBatches || requests.Load() != liveBatches+3 {
		t.Fatalf("completion = %q, %v; tools = %d, requests = %d", got, err, executions, requests.Load())
	}
}

func TestCodexFollowUpsAfterToolKeepOutputsBeforeMessages(t *testing.T) {
	ctx, add := followUpTestSource(t.Context())
	var requests atomic.Int32
	callIDs := []string{"first", "second", "skip1", "skip2"}
	outputs := []string{`{"content":"first result"}`, `{"content":"second result"}`}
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
					if i < len(outputs) {
						if out.Output != outputs[i] {
							t.Errorf("%q actual result = %q, want %q", id, out.Output, outputs[i])
						}
					} else {
						var skipped struct{ Error string }
						if err := json.Unmarshal([]byte(out.Output), &skipped); err != nil || !strings.Contains(skipped.Error, "not executed due to a newer user message") {
							t.Errorf("%q skip result = %q, decode error = %v", id, out.Output, err)
						}
					}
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
			if err := ctx.Err(); err != nil {
				t.Errorf("follow-up canceled the tool: %v", err)
			}
		}
		return outputs[i]
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "fresh final" || executions != 2 || requests.Load() != 2 {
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
			emitCompletion(w, followUpTestAnswer("stale fallback"))
		case 3:
			checkFollowUpUsers(t, input, "test", "before first request", "before fallback", "during fallback")
			emitCompletion(w, followUpTestAnswer("fresh final"))
		default:
			t.Error("unexpected additional request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "fresh final" || requests.Load() != 3 {
		t.Fatalf("completion = %q, %v; requests = %d", got, err, requests.Load())
	}
}

type rejectingFollowUpStore struct {
	conversation.ContextStore
	reject func() error
}

func (s rejectingFollowUpStore) AddTurnInputs(context.Context, conversation.Key, int64, string) error {
	return s.reject()
}

func TestCodexFollowUpWriteFailureStopsTurn(t *testing.T) {
	for _, tc := range []struct {
		checkpoint              string
		wantRequests, wantTools int32
		cancelDuringWrite       bool
	}{
		{checkpoint: "before request"},
		{checkpoint: "before accepting final answer", wantRequests: 1, cancelDuringWrite: true},
		{checkpoint: "between tools", wantRequests: 1, wantTools: 1},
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

			store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			require.NoError(t, err)
			defer store.Close()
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
			key := conversation.Key{ChatID: 40, ThreadID: 5}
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
