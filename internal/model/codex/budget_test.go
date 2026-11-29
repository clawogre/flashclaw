package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func testToolBatch(first, count int) []map[string]any {
	batch := make([]map[string]any, 0, count)
	for i := first; i < first+count; i++ {
		batch = append(batch, functionCall(fmt.Sprintf("call_%d", i), "read_file", fmt.Sprintf("{\"step\":%d}", i)))
	}
	return batch
}

func TestCodexToolBudgetSynthesis(t *testing.T) {
	for _, tc := range []struct {
		name          string
		proposed      []int
		committed     int
		refusalReason string
	}{
		{"round boundary", slices.Repeat([]int{1}, tools.MaxRounds), tools.MaxRounds, "tool_budget_round_limit"},
		{"call boundary", []int{tools.MaxCallsPerTurn}, tools.MaxCallsPerTurn, "tool_budget_call_limit"},
		{"oversized initial batch", []int{tools.MaxCallsPerTurn + 1}, 0, "tool_budget_batch_limit"},
		{"oversized remaining batch", []int{tools.MaxCallsPerTurn - 1, 2}, tools.MaxCallsPerTurn - 1, "tool_budget_batch_limit"},
	} {
		for _, final := range []string{"answer", "unexpected call", "malformed stream"} {
			t.Run(tc.name+"/"+final, func(t *testing.T) {
				var requests atomic.Int32
				nextCall := 0
				m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
					n := int(requests.Add(1))
					var req struct {
						Input        []followUpTestItem
						Tools        json.RawMessage
						ToolChoice   string `json:"tool_choice"`
						Instructions string
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decode request: %v", err)
						return
					}
					if n <= len(tc.proposed) {
						if req.Tools == nil || req.ToolChoice != "" || req.Instructions != "System prompt" {
							t.Error("tools were disabled before the budget boundary")
						}
						count := tc.proposed[n-1]
						emitCompletion(w, append(testToolBatch(nextCall, count), followUpTestAnswer("proposed work"))...)
						nextCall += count
						return
					}
					if n != len(tc.proposed)+1 {
						t.Error("unexpected retry after synthesis")
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					if req.Tools != nil || req.ToolChoice != "" || !strings.HasPrefix(req.Instructions, "System prompt\n\n") ||
						!strings.Contains(req.Instructions, "existing tool results") || !strings.Contains(req.Instructions, "what remains undone") ||
						!strings.Contains(req.Instructions, "next steps") {
						t.Errorf("wrong tools-off synthesis request: tools=%s, choice=%q, instructions=%q", req.Tools, req.ToolChoice, req.Instructions)
					}
					var calls, results []string
					for _, item := range req.Input {
						switch item.Type {
						case "function_call":
							calls = append(calls, item.CallID)
						case "function_call_output":
							results = append(results, item.CallID)
							if item.Output != fmt.Sprintf("{\"step\":%d}", len(results)-1) {
								t.Errorf("wrong output for %q: %q", item.CallID, item.Output)
							}
						}
					}
					var wantIDs []string
					for i := range tc.committed {
						wantIDs = append(wantIDs, fmt.Sprintf("call_%d", i))
					}
					if !slices.Equal(calls, wantIDs) || !slices.Equal(results, wantIDs) {
						t.Errorf("synthesis input calls %q, outputs %q, want IDs %q", calls, results, wantIDs)
					}
					switch final {
					case "answer":
						emitCompletion(w, followUpTestAnswer("Partial answer; remaining steps"))
					case "unexpected call":
						emitCompletion(w, followUpTestAnswer("not a completed answer"), functionCall("extra", "read_file", "{}"))
					case "malformed stream":
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, "data: {malformed}\n\n")
					}
				})
				executions := 0
				m.tools = followUpTestTool(func(_ context.Context, _ string, args string) string {
					executions++
					return args
				})
				got, err := summaryTestComplete(t.Context(), m)
				wantReason := tc.refusalReason
				if final == "malformed stream" {
					wantReason = "sse_invalid_event"
				}
				if final == "answer" {
					if err != nil || got != "Partial answer; remaining steps" {
						t.Errorf("completion = %q, %v", got, err)
					}
				} else if got != "" || !errors.Is(err, ErrProtocol) || ProtocolReason(err) != wantReason {
					t.Errorf("completion = %q, %v, want ErrProtocol reason %q", got, err, wantReason)
				}
				if executions != tc.committed || int(requests.Load()) != len(tc.proposed)+1 {
					t.Fatalf("unexpected executions %d or model requests %d", executions, requests.Load())
				}
			})
		}
	}
}

func TestCodexBudgetSynthesisAcceptsInFlightSupplement(t *testing.T) {
	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	ctx, add := followUpTestSource(ctx)
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		input := followUpTestRequest(t, r, false)
		switch requests.Add(1) {
		case 1:
			emitCompletion(w, testToolBatch(0, tools.MaxCallsPerTurn)...)
		case 2:
			if len(input) != 2*tools.MaxCallsPerTurn+2 {
				t.Errorf("unexpected final input size: %d", len(input))
			} else {
				checkFollowUpUsers(t, input[len(input)-1:], "before synthesis")
			}
			add <- "during synthesis"
			emitCompletion(w, followUpTestAnswer("superseded"))
		case 3:
			if len(input) != 2*tools.MaxCallsPerTurn+3 {
				t.Errorf("unexpected updated input size: %d", len(input))
			} else {
				checkFollowUpUsers(t, input[len(input)-2:], "before synthesis", "during synthesis")
			}
			emitCompletion(w, followUpTestAnswer("final"))
		default:
			t.Error("unexpected extra model request")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	executions := 0
	m.tools = followUpTestTool(func(ctx context.Context, _, _ string) string {
		executions++
		if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("tool deadline = %v, want %v", got, deadline)
		}
		if executions == tools.MaxCallsPerTurn {
			add <- "before synthesis"
		}
		return "{}"
	})
	got, err := summaryTestComplete(ctx, m)
	if err != nil || got != "final" || requests.Load() != 3 || executions != tools.MaxCallsPerTurn {
		t.Fatalf("completion = %q, %v; tools = %d, requests = %d", got, err, executions, requests.Load())
	}
	if pending := conversation.TakeFollowUps(ctx); len(pending) != 0 {
		t.Fatalf("pending supplements = %q", pending)
	}
}
