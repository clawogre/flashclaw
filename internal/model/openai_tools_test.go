package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

const finalOpenAIResponse = `{"choices":[{"message":{"role":"assistant","content":"plain answer"},"finish_reason":"stop"}]}`

type openAIToolStub struct {
	calls   []string
	execute func(context.Context, string, string) string
}

func (*openAIToolStub) Definitions() []tools.Definition {
	return []tools.Definition{{Name: "lookup", Description: "Lookup text", Parameters: json.RawMessage(`{"type":"object"}`)}}
}

func (s *openAIToolStub) Execute(ctx context.Context, name, args string) string {
	s.calls = append(s.calls, args)
	if s.execute != nil {
		return s.execute(ctx, name, args)
	}
	return "result for " + args
}

func newMockOpenAI(t *testing.T, handler func(int, openAIRequest) string) (*OpenAI, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	svc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(requests.Add(1)) - 1
		if r.Method != http.MethodPost || r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("wrong method, path or authorization")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req openAIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		io.WriteString(w, handler(idx, req))
	}))
	t.Cleanup(svc.Close)
	p, err := NewOpenAI(svc.URL, "test-model", "test-key", testPrompt, svc.Client())
	if err != nil {
		t.Fatal(err)
	}
	return p, &requests
}

func fakeOpenAICall(id, args string) openAIToolCall {
	call := openAIToolCall{ID: id, Type: "function"}
	call.Function.Name, call.Function.Arguments = "lookup", args
	return call
}

func fakeOpenAIBatch(calls ...openAIToolCall) string {
	return fakeOpenAIBatchWithFinish("tool_calls", calls...)
}

func fakeOpenAIBatchWithFinish(finish string, calls ...openAIToolCall) string {
	msg, _ := json.Marshal(openAIMessage{Role: "assistant", ToolCalls: calls})
	return fmt.Sprintf(`{"choices":[{"message":%s,"finish_reason":%q}]}`, msg, finish)
}

func TestOpenAIToolChainingIsOrderedAndTurnLocal(t *testing.T) {
	first := fakeOpenAICall("call_1", `{"q":"first"}`)
	second := fakeOpenAICall("call_2", `{"q":"second"}`)
	third := fakeOpenAICall("call_3", `{"q":"third"}`)
	p, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
		if req.Model != "test-model" || len(req.Tools) != 1 || req.Tools[0].Type != "function" || req.Tools[0].Function.Name != "lookup" || req.Tools[0].Function.Description != "Lookup text" || string(req.Tools[0].Function.Parameters) != `{"type":"object"}` {
			t.Errorf("unexpected tool definitions: %+v", req.Tools)
		}
		want := []openAIMessage{textMessage("system", testPrompt), textMessage("user", "past question"), textMessage("assistant", "past answer"), textMessage("user", "current question")}
		appendBatch := func(calls ...openAIToolCall) {
			msg := openAIMessage{Role: "assistant", ToolCalls: calls}
			if len(calls) == 2 {
				text := "working, not final"
				msg.Content = &text
			}
			want = append(want, msg)
			for _, call := range calls {
				m := textMessage("tool", "result for "+call.Function.Arguments)
				m.ToolCallID = call.ID
				want = append(want, m)
			}
		}
		if i == 1 || i == 2 {
			appendBatch(first, second)
		}
		if i == 2 {
			appendBatch(third)
		}
		if i == 4 {
			appendBatch(first)
		}
		if !reflect.DeepEqual(req.Messages, want) {
			gotJSON, _ := json.Marshal(req.Messages)
			wantJSON, _ := json.Marshal(want)
			t.Errorf("request %d messages = %s, want %s", i, gotJSON, wantJSON)
		}
		switch i {
		case 0:
			return strings.Replace(fakeOpenAIBatch(first, second), `"content":null`, `"content":"working, not final"`, 1)
		case 1:
			return fakeOpenAIBatch(third)
		case 3:
			return fakeOpenAIBatch(first) // The same ID is valid in a new Complete.
		default:
			return finalOpenAIResponse
		}
	})
	stub := &openAIToolStub{}
	p.tools = stub
	history := []conversation.Message{{Role: "user", Content: "past question"}, {Role: "assistant", Content: "past answer"}, {Role: "user", Content: "current question"}}
	for range 2 {
		if got, err := p.Complete(t.Context(), history); err != nil || got != "plain answer" {
			t.Fatalf("reply = %q, err = %v", got, err)
		}
	}
	wantCalls := []string{first.Function.Arguments, second.Function.Arguments, third.Function.Arguments, first.Function.Arguments}
	if requests.Load() != 5 || !reflect.DeepEqual(stub.calls, wantCalls) {
		t.Fatalf("requests = %d, calls = %v, want %v", requests.Load(), stub.calls, wantCalls)
	}
}

func textMessage(role, content string) openAIMessage {
	return openAIMessage{Role: role, Content: &content}
}

func TestOpenAIWithToolsIsOptional(t *testing.T) {
	p, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
		switch i {
		case 0:
			if len(req.Tools) != 5 || req.Tools[2].Function.Name != "run_shell" {
				t.Error("WithTools did not advertise the five registry tools, including run_shell")
			}
		case 1:
			if req.Tools != nil {
				t.Error("text-only request advertised tools")
			}
			// Text-only mode continues to ignore unknown response fields.
			return `{"choices":[{"message":{"role":"assistant","content":"plain answer","tool_calls":{"not":"parsed"}}}]}`
		}
		return finalOpenAIResponse
	})
	if p.WithTools(tools.New(t.TempDir())) != p {
		t.Fatal("WithTools did not return the provider")
	}
	if got, err := p.Complete(t.Context(), nil); err != nil || got != "plain answer" {
		t.Fatalf("enabled reply = %q, err = %v", got, err)
	}
	p.WithTools(nil)
	if got, err := p.Complete(t.Context(), nil); err != nil || got != "plain answer" || requests.Load() != 2 {
		t.Fatalf("disabled reply = %q, err = %v, requests = %d", got, err, requests.Load())
	}
}

func TestOpenAIMalformedToolBatchDoesNotExecute(t *testing.T) {
	valid := fakeOpenAICall("call_1", `{"secret":"private-argument-marker"}`)
	other := fakeOpenAICall("call_2", `{}`)
	unsupportedType, unsupportedName := other, other
	unsupportedType.Type = "custom"
	unsupportedName.Function.Name = "private-unsupported-name"
	batchJSON := fakeOpenAIBatch(valid, other)
	for _, tt := range []struct{ name, response string }{
		{"missing ID", fakeOpenAIBatch(valid, fakeOpenAICall("", `{}`))},
		{"whitespace ID", fakeOpenAIBatch(valid, fakeOpenAICall(" ", `{}`))},
		{"duplicate ID", fakeOpenAIBatch(valid, valid)},
		{"unsupported type", fakeOpenAIBatch(valid, unsupportedType)},
		{"unsupported name", fakeOpenAIBatch(valid, unsupportedName)},
		{"wrong ID JSON type", strings.Replace(batchJSON, `"id":"call_2"`, `"id":2`, 1)},
		{"arguments not a JSON object string", fakeOpenAIBatch(valid, fakeOpenAICall("call_2", `[]`))},
		{"malformed arguments", fakeOpenAIBatch(valid, fakeOpenAICall("call_2", `{invalid`))},
		{"non-assistant role", strings.Replace(batchJSON, `"role":"assistant"`, `"role":"user"`, 1)},
		{"truncated", fakeOpenAIBatchWithFinish("length", valid, other)},
		{"legacy call", `{"choices":[{"message":{"role":"assistant","function_call":{"name":"lookup","arguments":"{}"}},"finish_reason":"function_call"}]}`},
		{"missing calls", `{"choices":[{"message":{"role":"assistant","content":"not final"},"finish_reason":"tool_calls"}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, requests := newMockOpenAI(t, func(int, openAIRequest) string { return tt.response })
			stub := &openAIToolStub{}
			p.tools = stub
			if got, err := p.Complete(t.Context(), nil); got != "" || !errors.Is(err, errInvalidOpenAIToolCall) || len(stub.calls) != 0 || requests.Load() != 1 {
				t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
			}
		})
	}
}

func TestOpenAIAmbiguousToolMetadataDoesNotExecute(t *testing.T) {
	batch := fakeOpenAIBatch(fakeOpenAICall("unambiguous", `{}`), fakeOpenAICall("ambiguous", `{}`))
	batch = strings.Replace(batch, `"id":"ambiguous"`, `"id":"ambiguous","id":null`, 1)
	p, requests := newMockOpenAI(t, func(int, openAIRequest) string { return batch })
	stub := &openAIToolStub{}
	p.tools = stub
	got, err := p.Complete(t.Context(), nil)
	if got != "" || err == nil || err.Error() != "invalid model response" || len(stub.calls) != 0 || requests.Load() != 1 {
		t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
	}
}

func TestOpenAIToolCapsAndDuplicateIDs(t *testing.T) {
	batch := func(round, count int) string {
		calls := make([]openAIToolCall, count)
		for i := range calls {
			calls[i] = fakeOpenAICall(fmt.Sprintf("call_%d_%d", round, i), `{}`)
		}
		return fakeOpenAIBatch(calls...)
	}
	for _, tt := range []struct {
		name                 string
		respond              func(int) string
		wantErr              string
		wantCalls, wantPosts int
	}{
		{"batch limit", func(i int) string { return batch(i, tools.MaxCallsPerTurn+1) }, "model tool call limit exceeded", 0, 1},
		{"cumulative limit", func(i int) string {
			if i == 0 {
				return batch(i, tools.MaxCallsPerTurn-1)
			}
			return batch(i, 2)
		}, "model tool call limit exceeded", tools.MaxCallsPerTurn - 1, 2},
		{"round limit", func(i int) string { return batch(i, 1) }, "model tool call limit exceeded", tools.MaxRounds, tools.MaxRounds + 1},
		{"exact call limit allows final text", func(i int) string {
			if i == 0 {
				return batch(i, tools.MaxCallsPerTurn)
			}
			return finalOpenAIResponse
		}, "", tools.MaxCallsPerTurn, 2},
		{"exact round limit allows final text", func(i int) string {
			if i < tools.MaxRounds {
				return batch(i, 1)
			}
			return finalOpenAIResponse
		}, "", tools.MaxRounds, tools.MaxRounds + 1},
		{"reused previous ID", func(i int) string {
			if i == 0 {
				return batch(i, 1)
			}
			return fakeOpenAIBatch(fakeOpenAICall("would_run_first", `{}`), fakeOpenAICall("call_0_0", `{}`))
		}, "invalid model tool call", 1, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, requests := newMockOpenAI(t, func(i int, _ openAIRequest) string { return tt.respond(i) })
			stub := &openAIToolStub{}
			p.tools = stub
			got, err := p.Complete(t.Context(), nil)
			if tt.wantErr == "" {
				if err != nil || got != "plain answer" {
					t.Fatalf("reply = %q, err = %v", got, err)
				}
			} else if got != "" || err == nil || err.Error() != tt.wantErr {
				t.Fatalf("reply = %q, err = %v, want %q", got, err, tt.wantErr)
			}
			if len(stub.calls) != tt.wantCalls || int(requests.Load()) != tt.wantPosts {
				t.Fatalf("calls = %d, requests = %d; want %d calls, %d requests", len(stub.calls), requests.Load(), tt.wantCalls, tt.wantPosts)
			}
		})
	}
}

func TestOpenAIToolRequestAndResponseSizeCaps(t *testing.T) {
	for _, tt := range []struct {
		name, history, response, wantErr string
		wantPosts                        int
	}{
		{"initial request", strings.Repeat("x", maxToolRequestBytes), finalOpenAIResponse, "model tool request exceeds size limit", 0},
		{"continuation preflight", strings.Repeat("x", maxToolRequestBytes/2), fakeOpenAIBatch(fakeOpenAICall("call_1", `{"q":"`+strings.Repeat("a", maxToolRequestBytes/2)+`"}`)), "model tool request exceeds size limit", 1},
		{"oversized response", "", fakeOpenAIBatch(fakeOpenAICall("call_1", `{}`)) + strings.Repeat(" ", maxResponseBytes), "model response exceeds size limit", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, requests := newMockOpenAI(t, func(int, openAIRequest) string { return tt.response })
			stub := &openAIToolStub{}
			p.tools = stub
			got, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: tt.history}})
			if got != "" || err == nil || err.Error() != tt.wantErr || len(stub.calls) != 0 || int(requests.Load()) != tt.wantPosts {
				t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
			}
		})
	}
}

func TestOpenAIToolOutputCaps(t *testing.T) {
	for _, tt := range []struct{ name, history, output string }{
		{"JSON-escaped result over per-result cap", "", strings.Repeat("<", maxToolResultBytes/5)},
		{"result over remaining transcript budget", strings.Repeat("x", maxToolRequestBytes-maxToolResultBytes/2), strings.Repeat("x", maxToolResultBytes*3/4)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
				if i == 0 {
					return fakeOpenAIBatch(fakeOpenAICall("big", `{}`), fakeOpenAICall("small", `{"small":true}`))
				}
				wantBig := textMessage("tool", `{"error":"tool result exceeds size limit"}`)
				wantBig.ToolCallID = "big"
				wantSmall := textMessage("tool", "small result")
				wantSmall.ToolCallID = "small"
				if len(req.Messages) != 5 || !reflect.DeepEqual(req.Messages[3:], []openAIMessage{wantBig, wantSmall}) {
					t.Error("wrong result substitution or order")
				}
				return finalOpenAIResponse
			})
			stub := &openAIToolStub{execute: func(_ context.Context, _, args string) string {
				if args == `{}` {
					return tt.output
				}
				return "small result"
			}}
			p.tools = stub
			got, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: tt.history}})
			if got != "plain answer" || err != nil || len(stub.calls) != 2 || requests.Load() != 2 {
				t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
			}
		})
	}
}

func TestOpenAIToolCancellationStopsBatch(t *testing.T) {
	p, requests := newMockOpenAI(t, func(int, openAIRequest) string {
		return fakeOpenAIBatch(fakeOpenAICall("call_1", `{}`), fakeOpenAICall("call_2", `{}`))
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stub := &openAIToolStub{execute: func(callCtx context.Context, _, _ string) string {
		if _, ok := callCtx.Deadline(); !ok {
			t.Error("tool call has no deadline")
		}
		cancel()
		return "private-output-marker"
	}}
	p.tools = stub
	if got, err := p.Complete(ctx, nil); got != "" || !errors.Is(err, context.Canceled) || len(stub.calls) != 1 || requests.Load() != 1 {
		t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
	}
}

func TestOpenAIFollowUpsPreserveCompletedTools(t *testing.T) {
	pending := make(chan string, 1)
	obsolete := fakeOpenAICall("obsolete", "{}")
	first := fakeOpenAICall("first", "{\"step\":1}")
	second := fakeOpenAICall("second", "{\"step\":2}")
	p, count := newMockOpenAI(t, func(i int, req openAIRequest) string {
		want := []openAIMessage{textMessage("system", testPrompt), textMessage("user", "initial")}
		if i >= 1 {
			want = append(want, textMessage("user", "correct the plan"))
		}
		if i >= 2 {
			toolResult := func(id, text string) openAIMessage {
				m := textMessage("tool", text)
				m.ToolCallID = id
				return m
			}
			want = append(want, openAIMessage{Role: "assistant", ToolCalls: []openAIToolCall{first, second}},
				toolResult(first.ID, "completed without interruption"),
				toolResult(second.ID, "{\"error\":\"skipped: newer user input\"}"),
				textMessage("user", "change remaining work"))
		}
		if i >= 3 {
			want = append(want, textMessage("user", "refine the answer"))
		}
		if !reflect.DeepEqual(want, req.Messages) {
			got, _ := json.Marshal(req.Messages)
			expected, _ := json.Marshal(want)
			t.Errorf("request %d messages = %s, want %s", i, got, expected)
		}
		switch i {
		case 0:
			pending <- "correct the plan"
			return fakeOpenAIBatch(obsolete)
		case 1:
			return fakeOpenAIBatch(first, second)
		case 2:
			pending <- "refine the answer"
			return strings.Replace(finalOpenAIResponse, "plain answer", "obsolete answer", 1)
		default:
			return finalOpenAIResponse
		}
	})
	stub := &openAIToolStub{execute: func(ctx context.Context, _, args string) string {
		if args == first.Function.Arguments {
			pending <- "change remaining work"
		}
		if err := ctx.Err(); err != nil {
			t.Errorf("in-flight tool was canceled: %v", err)
		}
		return "completed without interruption"
	}}
	p.tools = stub
	ctx := conversation.WithFollowUpSource(t.Context(), func() []string {
		select {
		case text := <-pending:
			return []string{text}
		default:
			return nil
		}
	})
	got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "initial"}})
	if err != nil || got != "plain answer" || count.Load() != 4 || !reflect.DeepEqual(stub.calls, []string{first.Function.Arguments}) {
		t.Fatalf("reply=%q, err=%v, requests=%d, tools=%v", got, err, count.Load(), stub.calls)
	}
}
