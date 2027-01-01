package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tools"
)

func fixtureModel(t *testing.T, h http.HandlerFunc) *Model {
	t.Helper()
	s := testSession(t, h)
	require.NoError(t, os.MkdirAll(s.state, 0700))
	access := mockAccess("workspace")
	require.NoError(t, writePrivate(filepath.Join(s.state, tokenFile), credentials{Access: access, Refresh: "refresh", Account: "workspace", Expires: time.Now().Add(time.Hour)}))
	m, err := NewModel(s, "test-model", "System prompt", "")
	require.NoError(t, err)
	return m
}

func emitCompletion(w http.ResponseWriter, output ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	payload, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": output}})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
}

func functionCall(id, name, data string) map[string]any {
	return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": name, "arguments": data, "status": "completed"}
}

func TestCodexReplaysToolResultsWithoutPersistingProviderState(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0700))
	path := filepath.Join(dir, "note.txt")
	const original = "markdown: 雪山\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0600))
	digest := sha256.Sum256([]byte(original))
	version := hex.EncodeToString(digest[:4])
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input              []map[string]any
			Tools              []map[string]any
			Store              *bool
			PreviousResponseID string `json:"previous_response_id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Store == nil || *req.Store || req.PreviousResponseID != "" || len(req.Tools) != 4 || req.Tools[0]["name"] != "read_file" || req.Tools[2]["name"] != "exec_command" {
			t.Error("wrong stateless tool request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch requests.Add(1) {
		case 1:
			emitCompletion(w, map[string]any{"type": "reasoning", "id": "rs_test", "summary": []any{}, "encrypted_content": "opaque"}, functionCall("read1", "read_file", `{"path":"../note.txt"}`))
		case 2:
			if len(req.Input) != 4 || req.Input[1]["encrypted_content"] != "opaque" || req.Input[2]["call_id"] != "read1" || req.Input[3]["call_id"] != "read1" || req.Input[3]["type"] != "function_call_output" {
				t.Error("missing turn-local continuation items")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var result map[string]any
			output, _ := req.Input[3]["output"].(string)
			if json.Unmarshal([]byte(output), &result) != nil || result["version"] != version || result["content"] != original || result["sha256"] != nil {
				t.Error("file result did not contain its exact short version and text")
			}
			args, err := json.Marshal(tools.WriteArgs{Path: path, StartChar: new(1), Content: new("# "), ExpectedVersion: &version})
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			emitCompletion(w, functionCall("write1", "write_file", string(args)))
		case 3:
			if len(req.Input) != 6 || req.Input[5]["call_id"] != "write1" || req.Input[5]["type"] != "function_call_output" {
				t.Error("missing write output")
			}
			emitCompletion(w, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "Done"}}})
		default:
			t.Error("unexpected extra model request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}).WithTools(tools.New(workspace))
	text, err := m.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "Read and update the note."}})
	got, readErr := os.ReadFile(path)
	if err != nil || text != "Done" || readErr != nil || string(got) != "# "+original || requests.Load() != 3 {
		t.Fatalf("tool round trip failed (reply %q, model error %v, read error %v, requests %d)", text, err, readErr, requests.Load())
	}
}

type countTool struct{ invocations atomic.Int32 }

func (*countTool) Definitions() []tools.Definition {
	return []tools.Definition{{Name: "read_file", Parameters: json.RawMessage("{}")}}
}

func (x *countTool) Execute(context.Context, string, string) string {
	x.invocations.Add(1)
	return "{}"
}

func TestCodexDoesNotExecuteUncommittedOrDuplicateCalls(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		h            http.HandlerFunc
	}{
		{"uncommitted", "sse_unexpected_eof", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"only\",\"name\":\"read_file\",\"arguments\":\"{}\"}}\n\n"); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		}},
		{"duplicate", "tool_call_duplicate", func(w http.ResponseWriter, _ *http.Request) {
			emitCompletion(w, functionCall("dup", "read_file", "{}"), functionCall("dup", "read_file", "{}"))
		}},
		{"unnamed", "tool_call_invalid", func(w http.ResponseWriter, _ *http.Request) {
			emitCompletion(w, functionCall("ok", "read_file", "{}"), functionCall("bad", "", "{}"))
		}},
		{"malformed arguments", "tool_call_invalid", func(w http.ResponseWriter, _ *http.Request) {
			emitCompletion(w, functionCall("ok", "read_file", "{}"), functionCall("bad", "read_file", "[1]"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					tc.h(w, r)
				} else {
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			runner := &countTool{}
			m.tools = runner
			got, err := m.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "Use a tool."}})
			if got != "" || !errors.Is(err, ErrProtocol) || ProtocolReason(fmt.Errorf("outer: %w", err)) != tc.reason ||
				strings.Contains(err.Error(), "private_tool_name") || runner.invocations.Load() != 0 || requests.Load() != 1 {
				t.Fatalf("unexpected result: %q, %v, executions=%d, requests=%d", got, err, runner.invocations.Load(), requests.Load())
			}
		})
	}
}

func TestCodexStopsToolRoundsOnError(t *testing.T) {
	const firstBatchSize = 10
	for _, tc := range []struct {
		name, reason string
		next         func(http.ResponseWriter)
	}{
		{"duplicate from an earlier batch", "tool_call_duplicate", func(w http.ResponseWriter) {
			emitCompletion(w, functionCall("new", "read_file", "{}"), functionCall("call_0", "read_file", "{}"))
		}},
		{"malformed stream", "sse_invalid_event", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := fmt.Fprint(w, "data: {malformed}\n\n"); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			m := fixtureModel(t, func(w http.ResponseWriter, _ *http.Request) {
				switch requests.Add(1) {
				case 1:
					emitCompletion(w, testToolBatch(0, firstBatchSize)...)
				case 2:
					tc.next(w)
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			runner := &countTool{}
			m.tools = runner
			got, err := summaryTestComplete(t.Context(), m)
			if got != "" || !errors.Is(err, ErrProtocol) || ProtocolReason(err) != tc.reason ||
				runner.invocations.Load() != firstBatchSize || requests.Load() != 2 {
				t.Fatalf("completion = %q, %v, want %q; executions = %d, requests = %d", got, err, tc.reason, runner.invocations.Load(), requests.Load())
			}
		})
	}
	t.Run("cancellation stops remaining tools", func(t *testing.T) {
		var requests atomic.Int32
		m := fixtureModel(t, func(w http.ResponseWriter, _ *http.Request) {
			if requests.Add(1) != 1 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			emitCompletion(w, testToolBatch(0, 2)...)
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		executed := 0
		m.tools = followUpTestTool(func(context.Context, string, string) string {
			executed++
			cancel()
			return `{"completed":true}`
		})
		if got, err := summaryTestComplete(ctx, m); got != "" || !errors.Is(err, context.Canceled) || executed != 1 || requests.Load() != 1 {
			t.Fatalf("completion = %q, %v, executions = %d, requests = %d", got, err, executed, requests.Load())
		}
	})
}

func TestCodexToolContinuationRequestBudget(t *testing.T) {
	const oldLimit = 2 << 20
	for _, tc := range []struct {
		name       string
		limit      int
		arguments  string
		wantOutput string
	}{
		{name: "default admits large result", arguments: `{}`, wantOutput: strings.Repeat("x", oldLimit)},
		{name: "fallback fits configured limit", limit: 2048, arguments: `{}`, wantOutput: model.ToolResultOverflow},
		{name: "preflight rejects batch before dispatch", limit: 2048, arguments: `{"q":"` + strings.Repeat("<", 512) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
				switch requests.Add(1) {
				case 1:
					emitCompletion(w, functionCall("first", "read_file", "{}"), functionCall("one", "read_file", tc.arguments))
				case 2:
					var req struct{ Input []map[string]any }
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Input) != 5 || req.Input[4]["output"] != tc.wantOutput {
						t.Error("wrong continuation output")
					}
					emitCompletion(w, followUpTestAnswer("done"))
				default:
					t.Error("unexpected request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}).WithImageRequestBudget(model.ImageRequestBudget{MaxBytes: tc.limit})
			if tc.wantOutput == "" {
				circuit := model.NewInferenceCircuit(nil)
				failCodexCircuitCalls(t, circuit, 10)
				m.WithInferenceCircuit(circuit)
			}
			executions := 0
			m.tools = followUpTestTool(func(context.Context, string, string) string {
				executions++
				if executions == 1 {
					return "first result"
				}
				return strings.Repeat("x", oldLimit)
			})
			got, err := summaryTestComplete(t.Context(), m)
			if tc.wantOutput == "" {
				require.ErrorIs(t, err, model.ErrChatRequestTooLarge)
				require.Zero(t, executions)
				_, err := summaryTestComplete(t.Context(), m)
				require.ErrorContains(t, err, "模型调用已暂停")
				require.EqualValues(t, 1, requests.Load())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "done", got)
			require.Equal(t, 2, executions)
			require.EqualValues(t, 2, requests.Load())
		})
	}
}

func TestCodexReplaysRemovedTelegramToolWithoutEnablingIt(t *testing.T) {
	const name = "send_telegram_media"
	const args = `{"kind":"photo","path":"media/outbound/example.jpg"}`
	output := `{"sent":true,"message_id":456}`
	messages := []conversation.Message{
		{Role: "user", Content: "earlier request"},
		{Role: "assistant", ToolRound: &conversation.ToolRound{Calls: []conversation.RecordedToolCall{
			{ID: "past", Name: name, Arguments: args, Result: &output},
		}}},
		{Role: "assistant", Content: "already sent"},
		{Role: "user", Content: "current request"},
	}
	for _, telegram := range []bool{true, false} {
		t.Run(fmt.Sprintf("telegram=%t", telegram), func(t *testing.T) {
			requests := 0
			m := finalReplyTestModel(t, summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req struct {
					Tools []tools.Definition
					Input []map[string]any
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				wantTools := 1
				if telegram {
					wantTools++
				}
				if len(req.Tools) != wantTools {
					t.Fatalf("unexpected tools: %+v", req.Tools)
				}
				for _, tool := range req.Tools {
					if tool.Name == name {
						t.Fatalf("advertised %q", name)
					}
				}
				if len(req.Input) < 5 || req.Input[1]["type"] != "function_call" || req.Input[1]["name"] != name ||
					req.Input[1]["arguments"] != args || req.Input[1]["call_id"] != "past" ||
					req.Input[2]["type"] != "function_call_output" || req.Input[2]["call_id"] != "past" || req.Input[2]["output"] != output {
					t.Fatalf("lost historical call/result: %+v", req.Input)
				}
				rec := httptest.NewRecorder()
				switch requests {
				case 0:
					emitCompletion(rec, followUpTestAnswer("Done"))
				case 1:
					emitCompletion(rec, functionCall("fresh", name, args))
				case 2:
					last := req.Input[len(req.Input)-1]
					output, _ := last["output"].(string)
					if last["type"] != "function_call_output" || last["call_id"] != "fresh" || !strings.Contains(output, "tool is not available") {
						t.Errorf("missing rejected tool result: %+v", last)
					}
					emitCompletion(rec, followUpTestAnswer("Corrected"))
				default:
					t.Error("unexpected request")
					rec.WriteHeader(http.StatusBadRequest)
				}
				requests++
				return rec.Result(), nil
			}))
			stub := &countTool{}
			m.tools = stub
			ctx := t.Context()
			if telegram {
				ctx = tools.WithTelegramQuestion(ctx, func(tools.TelegramQuestion) string { return "" })
			}
			if got, err := m.Complete(ctx, messages); err != nil || got != "Done" {
				t.Fatalf("replay returned %q, %v", got, err)
			}
			if got, err := m.Complete(ctx, messages); got != "Corrected" || err != nil {
				t.Fatalf("fresh call returned %q, %v", got, err)
			}
			if requests != 3 || stub.invocations.Load() != 0 {
				t.Fatalf("requests = %d, executions = %d", requests, stub.invocations.Load())
			}
		})
	}
}
