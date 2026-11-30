package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func fixtureModel(t *testing.T, h http.HandlerFunc) *Model {
	t.Helper()
	s := testSession(t, h)
	if err := os.MkdirAll(s.state, 0700); err != nil {
		t.Fatal(err)
	}
	access := mockAccess("workspace")
	if err := writePrivate(filepath.Join(s.state, tokenFile), credentials{Access: access, Refresh: "refresh", Account: "workspace", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	m, err := NewModel(s, "test-model", "System prompt", "")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func emitCompletion(w http.ResponseWriter, output ...map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	payload, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": output}})
	fmt.Fprintf(w, "data: %s\n\n", payload)
}

func functionCall(id, name, data string) map[string]any {
	return map[string]any{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": name, "arguments": data, "status": "completed"}
}

func TestCodexReplaysToolResultsWithoutPersistingProviderState(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "note.txt")
	const original = "markdown: 雪山\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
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
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Store == nil || *req.Store || req.PreviousResponseID != "" || len(req.Tools) != 5 || req.Tools[0]["name"] != "read_file" || req.Tools[2]["name"] != "run_shell" {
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
			fmt.Fprint(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"call_id\":\"only\",\"name\":\"read_file\",\"arguments\":\"{}\"}}\n\n")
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
		{"unknown at end of large batch", "tool_unavailable", func(w http.ResponseWriter, _ *http.Request) {
			batch := testToolBatch(0, 10)
			batch = append(batch, functionCall("last", "private_tool_name", "{}"))
			emitCompletion(w, batch...)
		}},
		{"tools disabled", "tool_calls_disabled", func(w http.ResponseWriter, _ *http.Request) {
			emitCompletion(w, functionCall("one", "read_file", "{}"))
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
			if tc.reason != "tool_calls_disabled" {
				m.tools = runner
			}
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
			fmt.Fprint(w, "data: {malformed}\n\n")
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

func TestCodexRejectsToolContinuationThatExceedsRequestSize(t *testing.T) {
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) != 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		emitCompletion(w, functionCall("one", "read_file", "{}"))
	})
	executions := 0
	m.tools = followUpTestTool(func(context.Context, string, string) string {
		executions++
		return strings.Repeat("x", 2<<20)
	})
	got, err := summaryTestComplete(t.Context(), m)
	if got != "" || err == nil || err.Error() != "Codex request exceeds size limit" || executions != 1 || requests.Load() != 1 {
		t.Fatalf("completion = %q, %v; executions = %d, requests = %d", got, err, executions, requests.Load())
	}
}

func TestCodexTelegramToolOnlyAdvertisedInBoundTurn(t *testing.T) {
	const name = "send_telegram_media"
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []map[string]any
			Input []map[string]any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		i := requests.Add(1)
		if i == 3 {
			for _, tool := range req.Tools {
				if tool["name"] == name {
					t.Error("standalone request advertised Telegram upload")
				}
			}
		} else if len(req.Tools) != 6 || req.Tools[5]["name"] != name {
			t.Errorf("missing Telegram turn tool: %+v", req.Tools)
		}
		if i == 1 {
			emitCompletion(w, functionCall("upload", name, `{"kind":"photo","path":"media/outbound/example.jpg"}`))
			return
		}
		if i == 2 {
			last := req.Input[len(req.Input)-1]
			output, _ := last["output"].(string)
			if last["call_id"] != "upload" || !strings.Contains(output, `"message_id":456`) {
				t.Errorf("wrong upload continuation: %+v", last)
			}
		}
		emitCompletion(w, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "Done"}}})
	}).WithTools(tools.New(t.TempDir()))
	sends := 0
	ctx := tools.WithTelegramMediaSender(t.Context(), func(_ context.Context, got tools.TelegramMediaArgs) (int, error) {
		sends++
		if got.Kind != "photo" || got.Path != "media/outbound/example.jpg" {
			t.Errorf("wrong tool arguments: %+v", got)
		}
		return 456, nil
	})
	messages := []conversation.Message{{Role: "user", Content: "send example"}}
	for _, requestCtx := range []context.Context{ctx, t.Context()} {
		if got, err := m.Complete(requestCtx, messages); err != nil || got != "Done" {
			t.Fatalf("reply %q, %v", got, err)
		}
	}
	if requests.Load() != 3 || sends != 1 {
		t.Fatalf("got %d requests and %d uploads", requests.Load(), sends)
	}
}
