package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/tools"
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
		if _, err := io.WriteString(w, handler(idx, req)); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	t.Cleanup(svc.Close)
	p, err := NewOpenAI(svc.URL, "test-model", "test-key", testPrompt, svc.Client())
	require.NoError(t, err)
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
			if len(req.Tools) != 4 || req.Tools[2].Function.Name != "exec_command" {
				t.Error("WithTools did not advertise the four registry tools, including exec_command")
			}
		case 1, 2, 3:
			assert.Nil(t, req.Tools, "text-only request advertised tools")
			if i >= 2 {
				return `{"choices":[{"message":{"role":"assistant","content":"plain answer","tool_calls":{"not":"parsed"}}` + []string{"", `,"finish_reason":"stop"`}[i-2] + `}]}`
			}
			return `{"choices":[{"message":{"role":"assistant","content":"plain answer","unknown_extension":{"not":"parsed"}}}]}`
		}
		return finalOpenAIResponse
	})
	require.Same(t, p, p.WithTools(tools.New(t.TempDir())))
	if got, err := p.Complete(t.Context(), nil); err != nil || got != "plain answer" {
		t.Fatalf("enabled reply = %q, err = %v", got, err)
	}
	p.WithTools(nil)
	if got, err := p.Complete(t.Context(), nil); err != nil || got != "plain answer" || requests.Load() != 2 {
		t.Fatalf("disabled reply = %q, err = %v, requests = %d", got, err, requests.Load())
	}
	for _, count := range []int32{3, 4} {
		got, err := p.Complete(t.Context(), nil)
		assert.ErrorIs(t, err, errInvalidOpenAIToolCall)
		assert.Empty(t, got)
		require.Equal(t, count, requests.Load(), "malformed tools must not trigger another request")
	}
}

func TestOpenAIRecoversUnadvertisedCallWithNoTools(t *testing.T) {
	p, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
		assert.Empty(t, req.Tools)
		if i == 0 {
			return fakeOpenAIBatch(fakeOpenAICall("lookup", `{}`))
		}
		if assert.Len(t, req.Messages, 4) {
			result := req.Messages[3]
			assert.Equal(t, "tool", result.Role)
			assert.Equal(t, "lookup", result.ToolCallID)
			if assert.NotNil(t, result.Content) {
				assert.Contains(t, *result.Content, "tool is not available in this turn")
			}
		}
		return finalOpenAIResponse
	})
	got, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
	require.NoError(t, err)
	assert.Equal(t, "plain answer", got)
	assert.EqualValues(t, 2, requests.Load())
}

func TestOpenAIMalformedToolBatchDoesNotExecute(t *testing.T) {
	valid := fakeOpenAICall("call_1", `{"secret":"private-argument-marker"}`)
	other := fakeOpenAICall("call_2", `{}`)
	unsupportedType := other
	unsupportedType.Type = "custom"
	batchJSON := fakeOpenAIBatch(valid, other)
	for _, tt := range []struct{ name, response string }{
		{"missing ID", fakeOpenAIBatch(valid, fakeOpenAICall("", `{}`))},
		{"whitespace ID", fakeOpenAIBatch(valid, fakeOpenAICall(" ", `{}`))},
		{"duplicate ID", fakeOpenAIBatch(valid, valid)},
		{"unsupported type", fakeOpenAIBatch(valid, unsupportedType)},
		{"wrong ID JSON type", strings.Replace(batchJSON, `"id":"call_2"`, `"id":2`, 1)},
		{"arguments not a JSON object string", fakeOpenAIBatch(valid, fakeOpenAICall("call_2", `[]`))},
		{"malformed arguments", fakeOpenAIBatch(valid, fakeOpenAICall("call_2", `{invalid`))},
		{"non-assistant role", strings.Replace(batchJSON, `"role":"assistant"`, `"role":"user"`, 1)},
		{"truncated", fakeOpenAIBatchWithFinish("length", valid, other)},
		{"legacy call", `{"choices":[{"message":{"role":"assistant","function_call":{"name":"lookup","arguments":"{}"}},"finish_reason":"function_call"}]}`},
		{"legacy finish without call", `{"choices":[{"message":{"role":"assistant"},"finish_reason":"function_call"}]}`},
		{"legacy call without arguments", `{"choices":[{"message":{"role":"assistant","function_call":{"name":"lookup"}},"finish_reason":"function_call"}]}`},
		{"missing calls", `{"choices":[{"message":{"role":"assistant","content":"not final"},"finish_reason":"tool_calls"}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, requests := newMockOpenAI(t, func(int, openAIRequest) string { return tt.response })
			stub := &openAIToolStub{}
			p.tools = stub
			var reports [][2]string
			ctx := tools.WithInvalidToolCallSink(t.Context(), func(name, arguments string) {
				reports = append(reports, [2]string{name, arguments})
			})
			if got, err := p.Complete(ctx, nil); got != "" || !errors.Is(err, errInvalidOpenAIToolCall) || len(stub.calls) != 0 || requests.Load() != 1 {
				t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
			}
			switch tt.name {
			case "legacy call":
				assert.Equal(t, [][2]string{{"lookup", `{}`}}, reports)
			case "legacy finish without call", "legacy call without arguments":
				assert.Empty(t, reports)
			}
		})
	}
}

func TestOpenAICorrectsToolCallsInSameTurn(t *testing.T) {
	first := fakeOpenAICall("first", `{"path":"fixture"}`)
	first.Function.Name = "read_file"
	unknown, missing, wrongType := first, first, first
	unknown.ID, unknown.Function.Name = "unknown", "old_tool_name"
	missing.ID, missing.Function.Arguments = "missing", `{}`
	wrongType.ID, wrongType.Function.Arguments = "type", `{"path":123}`
	fixed := first
	fixed.ID = "fixed"
	p, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
		switch i {
		case 0:
			return fakeOpenAIBatch(first)
		case 1:
			return fakeOpenAIBatch(unknown, missing, wrongType)
		case 2:
			results := map[string]string{}
			for _, msg := range req.Messages {
				if msg.Role == "tool" && msg.Content != nil {
					results[msg.ToolCallID] = *msg.Content
				}
			}
			assert.Len(t, results, 4)
			assert.Contains(t, results["first"], "version")
			assert.Contains(t, results["unknown"], "tool is not available")
			assert.Contains(t, results["missing"], "path is required")
			assert.Contains(t, results["type"], "wrong type for path")
			return fakeOpenAIBatch(fixed)
		default:
			assert.Equal(t, "fixed", req.Messages[len(req.Messages)-1].ToolCallID)
			return finalOpenAIResponse
		}
	})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture"), []byte("test"), 0600))
	p.WithTools(tools.New(dir))
	var reads int
	ctx := tools.WithActivitySink(t.Context(), func(name, _ string) {
		assert.Equal(t, "read_file", name)
		reads++
	})
	got, err := p.Complete(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, "plain answer", got)
	assert.Equal(t, 2, reads)
	assert.EqualValues(t, 4, requests.Load())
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

func TestOpenAIToolCallsContinuePastFormerLimits(t *testing.T) {
	batches := []int{10, 1, 1, 1, 1, 1}
	p, requests := newMockOpenAI(t, func(i int, req openAIRequest) string {
		if i > len(batches) {
			t.Error("unexpected extra request")
			return finalOpenAIResponse
		}
		var results []string
		for _, message := range req.Messages {
			if message.Role == "tool" {
				results = append(results, message.ToolCallID)
			}
		}
		var want []string
		for j, count := range batches[:i] {
			for k := range count {
				want = append(want, fmt.Sprintf("call_%d_%d", j, k))
			}
		}
		assert.Equal(t, want, results, "request %d results = %v, want %v", i, results, want)
		if i == len(batches) {
			return finalOpenAIResponse
		}
		calls := make([]openAIToolCall, batches[i])
		for j := range calls {
			calls[j] = fakeOpenAICall(fmt.Sprintf("call_%d_%d", i, j), "{}")
		}
		return fakeOpenAIBatch(calls...)
	})
	stub := &openAIToolStub{}
	p.tools = stub
	if got, err := p.Complete(t.Context(), nil); err != nil || got != "plain answer" || len(stub.calls) != 15 || requests.Load() != int32(len(batches)+1) {
		t.Fatalf("reply = %q, err = %v, tool calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
	}
}

func TestOpenAIRejectsDuplicateIDsFromEarlierBatches(t *testing.T) {
	call := fakeOpenAICall("already_used", "{}")
	p, requests := newMockOpenAI(t, func(i int, _ openAIRequest) string {
		if i == 0 {
			return fakeOpenAIBatch(call)
		}
		return fakeOpenAIBatch(fakeOpenAICall("would_run_first", "{}"), call)
	})
	stub := &openAIToolStub{}
	p.tools = stub
	if got, err := p.Complete(t.Context(), nil); got != "" || !errors.Is(err, errInvalidOpenAIToolCall) || len(stub.calls) != 1 || requests.Load() != 2 {
		t.Fatalf("reply = %q, err = %v, tool calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
	}
}

const fixtureChatLimit = 1 << 20

func TestOpenAIToolRequestAndResponseSizeCaps(t *testing.T) {
	continuationInput := strings.Repeat("x", fixtureChatLimit/2)
	continuationResponse := fakeOpenAIBatch(fakeOpenAICall("call_1", `{"q":"`+strings.Repeat("a", fixtureChatLimit/2)+`"}`))
	for _, tt := range []struct {
		name, history, response, wantErr string
		wantPosts, priorFailures         int
	}{
		{"initial request", strings.Repeat("x", fixtureChatLimit), finalOpenAIResponse, ErrChatRequestTooLarge.Error(), 0, 0},
		{"continuation preflight", continuationInput, continuationResponse, ErrChatRequestTooLarge.Error(), 1, 10},
		{"continuation preflight counted once", continuationInput, continuationResponse, ErrChatRequestTooLarge.Error(), 1, 9},
		{"oversized response", "", fakeOpenAIBatch(fakeOpenAICall("call_1", `{}`)) + strings.Repeat(" ", maxResponseBytes), "model response exceeds size limit", 1, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, requests := newMockOpenAI(t, func(i int, _ openAIRequest) string {
				if i == 0 {
					return tt.response
				}
				return finalOpenAIResponse
			})
			stub := &openAIToolStub{}
			p.WithImageRequestBudget(ImageRequestBudget{MaxBytes: fixtureChatLimit})
			p.tools = stub
			var circuit *InferenceCircuit
			if tt.priorFailures != 0 {
				circuit = NewInferenceCircuit(nil)
				failCircuitCalls(t, circuit, tt.priorFailures)
				p.WithInferenceCircuit(circuit)
			}
			ctx := t.Context()
			got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: tt.history}})
			if got != "" || err == nil || err.Error() != tt.wantErr || len(stub.calls) != 0 || int(requests.Load()) != tt.wantPosts {
				t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
			}
			if circuit == nil {
				return
			}
			require.ErrorIs(t, err, ErrChatRequestTooLarge)
			wantPosts := tt.wantPosts
			if tt.priorFailures == 9 {
				_, err = p.Complete(ctx, circuitFixtureInput)
				require.NoError(t, err, "the preflight failure takes the count to 10, not 11")
				wantPosts++
				failCircuitCalls(t, circuit, 1)
			}
			_, err = p.Complete(ctx, circuitFixtureInput)
			require.ErrorContains(t, err, "模型调用已暂停")
			assert.EqualValues(t, wantPosts, requests.Load())
		})
	}
}

func TestOpenAIToolPreflightDoesNotBorrowBudgetForUnadvertisedImageTool(t *testing.T) {
	calls := []openAIToolCall{fakeOpenAICall("first", `{}`), fakeOpenAICall("lookup_image", `{"id":"`+strings.Repeat("<", 512)+`"}`)}
	calls[1].Function.Name = conversation.ImageRetrievalTool
	p, posts := newMockOpenAI(t, func(i int, req openAIRequest) string {
		assert.Zero(t, i, "over-budget batch must not produce a continuation")
		assert.Len(t, req.Tools, 1)
		return fakeOpenAIBatch(calls...)
	})
	stub := new(openAIToolStub)
	p.tools = stub
	p.WithImageRequestBudget(ImageRequestBudget{MaxBytes: 2048})
	_, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
	// A rejected function name can stop this earlier. If it reaches result
	// preflight, its name must not make the over-budget batch executable.
	require.Error(t, err)
	assert.True(t, errors.Is(err, errInvalidOpenAIToolCall) || errors.Is(err, ErrChatRequestTooLarge), "%v", err)
	assert.Empty(t, stub.calls)
	assert.EqualValues(t, 1, posts.Load())
}

func TestOpenAIChatDefaultAdmitsLargeTextWithOrWithoutTools(t *testing.T) {
	for _, useTools := range []bool{false, true} {
		t.Run(fmt.Sprint(useTools), func(t *testing.T) {
			p, posts := newMockOpenAI(t, func(i int, req openAIRequest) string {
				if useTools && i == 0 {
					return fakeOpenAIBatch(fakeOpenAICall("lookup", `{}`))
				}
				if useTools {
					last := req.Messages[len(req.Messages)-1]
					if assert.NotNil(t, last.Content) {
						assert.Equal(t, "result for {}", *last.Content)
					}
				}
				return finalOpenAIResponse
			})
			wantPosts := 1
			if useTools {
				p.tools = new(openAIToolStub)
				wantPosts++
			}
			got, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: strings.Repeat("x", (2<<20)+1)}})
			require.NoError(t, err)
			assert.Equal(t, "plain answer", got)
			assert.EqualValues(t, wantPosts, posts.Load())
		})
	}
}

func TestOpenAIToolOutputCaps(t *testing.T) {
	for _, tt := range []struct{ name, history, output string }{
		{"JSON-escaped result over per-result cap", "", strings.Repeat("<", maxToolResultBytes/5)},
		{"result over remaining transcript budget", strings.Repeat("x", fixtureChatLimit-maxToolResultBytes/2), strings.Repeat("x", maxToolResultBytes*3/4)},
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
			p.WithImageRequestBudget(ImageRequestBudget{MaxBytes: fixtureChatLimit})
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
		if deadline, ok := callCtx.Deadline(); ok {
			t.Errorf("provider imposed an unexpected turn deadline: %v", deadline)
		}
		cancel()
		return "private-output-marker"
	}}
	p.tools = stub
	if got, err := p.Complete(ctx, nil); got != "" || !errors.Is(err, context.Canceled) || len(stub.calls) != 1 || requests.Load() != 1 {
		t.Fatalf("reply = %q, err = %v, calls = %d, requests = %d", got, err, len(stub.calls), requests.Load())
	}
}

func TestOpenAIFollowUpsPreserveToolsAndFinal(t *testing.T) {
	pending := make(chan string, 3)
	first := fakeOpenAICall("first", `{"step":1}`)
	second := fakeOpenAICall("second", `{"step":2}`)
	p, count := newMockOpenAI(t, func(i int, req openAIRequest) string {
		switch i {
		case 0:
			pending <- "during inference"
			return fakeOpenAIBatch(first, second)
		case 1:
			want := []openAIMessage{textMessage("system", testPrompt), textMessage("user", "initial"), toolAssistantMessage("", []openAIToolCall{first, second}),
				{Role: "tool", ToolCallID: first.ID, Content: new(first.Function.Arguments)},
				{Role: "tool", ToolCallID: second.ID, Content: new(second.Function.Arguments)},
				textMessage("user", "during inference"), textMessage("user", "during tool")}
			assert.Equal(t, want, req.Messages)
			pending <- "during final"
		default:
			t.Error("unexpected request after final answer")
		}
		return finalOpenAIResponse
	})
	stub := &openAIToolStub{execute: func(ctx context.Context, _, args string) string {
		if args == first.Function.Arguments {
			pending <- "during tool"
		}
		assert.NoError(t, ctx.Err())
		return args
	}}
	p.tools = stub
	ctx := conversation.WithUserInputFollowUpSource(t.Context(), func() ([]conversation.UserInput, error) {
		var batch []string
		for {
			select {
			case text := <-pending:
				batch = append(batch, text)
			default:
				return conversationtest.TextInputs(batch...), nil
			}
		}
	})
	got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "initial"}})
	require.NoError(t, err)
	assert.Equal(t, "plain answer", got)
	assert.EqualValues(t, 2, count.Load())
	assert.Equal(t, []string{first.Function.Arguments, second.Function.Arguments}, stub.calls)
	left, err := conversationtest.TakeFollowUpTexts(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"during final"}, left)
}

func TestOpenAIReplaysRemovedTelegramToolWithoutEnablingIt(t *testing.T) {
	const name = "send_telegram_media"
	const args = `{"kind":"document","path":"media/outbound/example"}`
	output := `{"sent":true,"message_id":123}`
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
			client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req openAIRequest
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
					if tool.Function.Name == name {
						t.Fatalf("advertised %q", name)
					}
				}
				wantCall := fakeOpenAICall("past", args)
				wantCall.Function.Name = name
				if len(req.Messages) < 6 || !reflect.DeepEqual(req.Messages[2].ToolCalls, []openAIToolCall{wantCall}) ||
					!reflect.DeepEqual(req.Messages[3], openAIMessage{Role: "tool", ToolCallID: "past", Content: &output}) {
					t.Fatalf("lost historical call/result: %+v", req.Messages)
				}
				body := finalOpenAIResponse
				switch requests {
				case 0:
					require.Len(t, req.Messages, 6)
				case 1:
					require.Len(t, req.Messages, 6)
					wantCall.ID = "fresh"
					body = fakeOpenAIBatch(wantCall)
				case 2:
					require.Len(t, req.Messages, 8)
					rejected := req.Messages[7]
					require.Equal(t, "fresh", rejected.ToolCallID)
					require.NotNil(t, rejected.Content)
					require.Contains(t, *rejected.Content, "tool is not available")
				default:
					t.Fatal("unexpected extra request")
				}
				requests++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			p, err := NewOpenAI("https://model.invalid", "test-model", "fake-key", testPrompt, client)
			require.NoError(t, err)
			stub := &openAIToolStub{}
			p.tools = stub
			ctx := t.Context()
			if telegram {
				ctx = tools.WithTelegramQuestion(ctx, func(tools.TelegramQuestion) string { return "" })
			}
			if got, err := p.Complete(ctx, messages); err != nil || got != "plain answer" {
				t.Fatalf("replay returned %q, %v", got, err)
			}
			if got, err := p.Complete(ctx, messages); got != "plain answer" || err != nil {
				t.Fatalf("fresh call returned %q, %v", got, err)
			}
			if requests != 3 || len(stub.calls) != 0 {
				t.Fatalf("requests = %d, executed = %q", requests, stub.calls)
			}
		})
	}
}

func TestOpenAIRejectedToolCallReportsBeforeDispatch(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"not_a_tool", `{"x":1}`},
		{"lookup", `{invalid`},
		// The mock authenticates with "test-key". Its appearance in the
		// model response must not change the name or arguments shown.
		{"test-key", `{"x":"test-key"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := fakeOpenAICall("invalid", tc.args)
			call.Function.Name = tc.name
			p, _ := newMockOpenAI(t, func(i int, _ openAIRequest) string {
				if i == 0 {
					return fakeOpenAIBatch(call)
				}
				return finalOpenAIResponse
			})
			stub := &openAIToolStub{}
			p.tools = stub
			var rejected [][2]string
			ctx := tools.WithInvalidToolCallSink(t.Context(), func(name, args string) {
				rejected = append(rejected, [2]string{name, args})
			})
			got, err := p.Complete(ctx, nil)
			if json.Valid([]byte(tc.args)) {
				require.NoError(t, err)
				assert.Equal(t, "plain answer", got)
			} else {
				assert.ErrorIs(t, err, errInvalidOpenAIToolCall)
			}
			assert.Empty(t, stub.calls)
			assert.Equal(t, [][2]string{{tc.name, tc.args}}, rejected)
		})
	}
}

func TestOpenAIMalformedToolFieldsReportOnlyRejectedItem(t *testing.T) {
	for _, tc := range []struct{ name, id, wireArgs, wantArgs string }{
		{"object instead of string arguments", `"bad"`, `{"x":1}`, `{"x":1}`},
		{"number instead of string ID", `17`, `"{\"x\":2}"`, `{"x":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good, err := json.Marshal(fakeOpenAICall("valid", `{}`))
			require.NoError(t, err)
			body := fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[%s,{"id":%s,"type":"function","function":{"name":"lookup","arguments":%s}}]}}]}`, good, tc.id, tc.wireArgs)
			p, _ := newMockOpenAI(t, func(int, openAIRequest) string { return body })
			stub := &openAIToolStub{}
			p.tools = stub
			var reports [][2]string
			ctx := tools.WithInvalidToolCallSink(t.Context(), func(name, args string) {
				reports = append(reports, [2]string{name, args})
			})
			_, err = p.Complete(ctx, nil)
			require.ErrorIs(t, err, errInvalidOpenAIToolCall)
			assert.Empty(t, stub.calls)
			assert.Equal(t, [][2]string{{"lookup", tc.wantArgs}}, reports)
		})
	}
}
