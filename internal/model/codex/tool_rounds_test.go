package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
)

func TestCodexReportsOnlyAcceptedToolRoundText(t *testing.T) {
	const firstText = "Checking the initial source."
	const visible = " Checking the first source.\nThen I’ll compare the results. "
	const endpoint = "https://model.invalid/responses"
	state := t.TempDir()
	require.NoError(t, os.Chmod(state, 0700))
	session, err := NewSession(state)
	require.NoError(t, err)
	cred := credentials{Access: mockAccess("test"), Refresh: "test-refresh", Account: "test", Expires: time.Now().Add(time.Hour)}
	require.NoError(t, writePrivate(filepath.Join(session.state, tokenFile), cred))
	ctx, add := followUpTestSource(t.Context())
	requests := 0
	session.client.endpoints = endpoints{responses: endpoint}
	session.client.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		if r.URL.String() != endpoint {
			return nil, fmt.Errorf("unexpected test endpoint %s", r.URL)
		}
		input := followUpTestRequest(t, r, false)
		w := httptest.NewRecorder()
		requests++
		switch requests {
		case 1:
			add <- "use this update"
			emitCompletion(w, followUpTestAnswer(firstText), functionCall("initial", "read_file", "{}"))
		case 2:
			require.Len(t, input, 5)
			checkFollowUpUsers(t, input[:1], "test")
			assert.Equal(t, "assistant", input[1].Role)
			assert.Equal(t, "function_call", input[2].Type)
			assert.Equal(t, "function_call_output", input[3].Type)
			checkFollowUpUsers(t, input[4:], "use this update")
			reasoning := map[string]any{
				"type": "reasoning", "id": "rs_test",
				"summary": []map[string]string{{"type": "summary_text", "text": "separate reasoning summary"}},
			}
			emitCompletion(w, reasoning, followUpTestAnswer(visible), functionCall("a", "read_file", "{}"), functionCall("b", "read_file", "{}"))
		case 3:
			if !slices.ContainsFunc(input, func(item followUpTestItem) bool {
				return item.Role == "assistant" && len(item.Content) == 1 && item.Content[0].Text == visible
			}) {
				t.Errorf("continuation omitted the original assistant text: %+v", input)
			}
			emitCompletion(w, functionCall("c", "read_file", "{}"))
		case 4:
			emitCompletion(w, followUpTestAnswer(" \t\n\u3000"), functionCall("d", "read_file", "{}"))
		case 5:
			emitCompletion(w, followUpTestAnswer("final answer"))
		default:
			return nil, fmt.Errorf("unexpected model request %d", requests)
		}
		return w.Result(), nil
	})
	m, err := NewModel(session, "test-model", "System prompt", "")
	require.NoError(t, err)
	var reported []string
	ctx = conversation.WithToolRoundTextSink(ctx, func(text string) { reported = append(reported, text) })
	executions := 0
	m.tools = followUpTestTool(func(context.Context, string, string) string {
		executions++
		want := []string{firstText}
		if executions > 1 {
			want = append(want, visible)
		}
		if !slices.Equal(reported, want) {
			t.Errorf("text reported before tool %d = %q, want %q", executions, reported, want)
		}
		return "tool result"
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "final answer" || executions != 5 || requests != 5 || !slices.Equal(reported, []string{firstText, visible}) {
		t.Fatalf("completion = %q, %v; tools = %d, requests = %d, reported = %q", got, err, executions, requests, reported)
	}
}

func testToolBatch(first, count int) []map[string]any {
	batch := make([]map[string]any, 0, count)
	for i := first; i < first+count; i++ {
		batch = append(batch, functionCall(fmt.Sprintf("call_%d", i), "read_file", fmt.Sprintf("{\"step\":%d}", i)))
	}
	return batch
}

func toolContinuationInput(t *testing.T, r *http.Request) []followUpTestItem {
	t.Helper()
	var req struct {
		Input        []followUpTestItem
		Tools        []struct{ Type, Name string }
		ToolChoice   string `json:"tool_choice"`
		Instructions string
	}
	assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode request")
	if len(req.Tools) != 1 || req.Tools[0].Type != "function" || req.Tools[0].Name != "read_file" ||
		req.ToolChoice != "" || req.Instructions != "System prompt" {
		t.Errorf("unexpected continuation settings: tools=%+v, choice=%q, instructions=%q", req.Tools, req.ToolChoice, req.Instructions)
	}
	return req.Input
}

func checkToolBatchHistory(t *testing.T, input []followUpTestItem, batches []int) {
	t.Helper()
	wantItems := 1
	for _, count := range batches {
		wantItems += 2 * count
	}
	if len(input) != wantItems {
		t.Errorf("input has %d items, want %d for batches %v", len(input), wantItems, batches)
		return
	}
	checkFollowUpUsers(t, input[:1], "test")
	pos, step := 1, 0
	for _, count := range batches {
		for i := range count {
			id := fmt.Sprintf("call_%d", step)
			if call := input[pos+i]; call.Type != "function_call" || call.CallID != id {
				t.Errorf("call %d = %+v, want %q", step, call, id)
			}
			wantOutput := fmt.Sprintf("{\"step\":%d}", step)
			out := input[pos+count+i]
			if out.Type != "function_call_output" || out.CallID != id || out.Output != wantOutput {
				t.Errorf("output %d = %+v, want output for %q with %s", step, out, id, wantOutput)
			}
			step++
		}
		pos += 2 * count
	}
}

func TestCodexCompletesAfterManyToolCalls(t *testing.T) {
	for _, tc := range []struct {
		name    string
		batches []int
	}{
		{"six successive batches", []int{2, 2, 2, 2, 2, 2}},
		{"ten calls in one batch", []int{10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
				n := int(requests.Add(1)) - 1
				if n > len(tc.batches) {
					t.Error("unexpected additional request")
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				input := toolContinuationInput(t, r)
				checkToolBatchHistory(t, input, tc.batches[:n])
				if n == len(tc.batches) {
					emitCompletion(w, followUpTestAnswer("final answer"))
					return
				}
				first := 0
				for _, count := range tc.batches[:n] {
					first += count
				}
				emitCompletion(w, testToolBatch(first, tc.batches[n])...)
			})
			executions := 0
			m.tools = followUpTestTool(func(_ context.Context, name, args string) string {
				if want := fmt.Sprintf("{\"step\":%d}", executions); name != "read_file" || args != want {
					t.Errorf("execution %d = %s %s, want read_file %s", executions, name, args, want)
				}
				executions++
				return args
			})
			got, err := summaryTestComplete(t.Context(), m)
			wantExecutions := 0
			for _, count := range tc.batches {
				wantExecutions += count
			}
			if err != nil || got != "final answer" || executions != wantExecutions || int(requests.Load()) != len(tc.batches)+1 {
				t.Fatalf("completion = %q, %v; tools = %d, requests = %d", got, err, executions, requests.Load())
			}
		})
	}
}

func TestCodexFollowUpsAfterLargeBatchPreserveResultsAndDeadline(t *testing.T) {
	const callCount = 10
	const historySize = 1 + 2*callCount
	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	ctx, add := followUpTestSource(ctx)
	checkInput := func(input []followUpTestItem, followUps ...string) {
		if len(input) != historySize+len(followUps) {
			t.Errorf("unexpected continuation input size: %d", len(input))
			return
		}
		checkToolBatchHistory(t, input[:historySize], []int{callCount})
		checkFollowUpUsers(t, input[historySize:], followUps...)
	}
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		input := toolContinuationInput(t, r)
		switch requests.Add(1) {
		case 1:
			checkFollowUpUsers(t, input, "test")
			emitCompletion(w, testToolBatch(0, callCount)...)
		case 2:
			checkInput(input, "during last tool")
			add <- "during final answer"
			emitCompletion(w, followUpTestAnswer("final answer"))
		default:
			t.Error("unexpected additional request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	executions := 0
	m.tools = followUpTestTool(func(ctx context.Context, _, args string) string {
		executions++
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("tool deadline = %v, want %v", got, deadline)
		}
		if executions == callCount {
			add <- "during last tool"
			assert.NoError(t, ctx.Err(), "follow-up canceled the tool")
		}
		return args
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "final answer" || requests.Load() != 2 || executions != callCount {
		t.Fatalf("completion = %q, %v; tools = %d, requests = %d", got, err, executions, requests.Load())
	}
	if pending, err := conversationtest.TakeFollowUpTexts(ctx); err != nil || len(pending) != 1 || pending[0] != "during final answer" {
		t.Fatalf("pending follow-ups = %q, err=%v", pending, err)
	}
}
