package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

const summaryTestFinal = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"unsolicited","summary":[{"type":"summary_text","text":"unsolicited"}]},{"type":"message","content":[{"type":"output_text","text":"final answer"}]}]}}`

func summaryTestEvents(w io.Writer, events ...string) {
	for _, event := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", strings.ReplaceAll(event, "\n", "\ndata: "))
	}
}

func summaryTestRequest(t *testing.T, r *http.Request, enabled bool) map[string]json.RawMessage {
	t.Helper()
	var request map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		t.Errorf("invalid request: %v", err)
		return nil
	}
	if enabled {
		var reasoning map[string]string
		if err := json.Unmarshal(request["reasoning"], &reasoning); err != nil || !reflect.DeepEqual(reasoning, map[string]string{"summary": "auto"}) {
			t.Errorf("wrong reasoning option: %s (%v)", request["reasoning"], err)
		}
	} else if request["reasoning"] != nil {
		t.Errorf("unexpected reasoning option: %s", request["reasoning"])
	}
	return request
}

func summaryTestComplete(ctx context.Context, m *Model) (string, error) {
	return m.Complete(ctx, []conversation.Message{{Role: "user", Content: "test"}})
}

func TestReasoningSummaryStreamsOnlyCompletedPublicParts(t *testing.T) {
	allowTerminal := make(chan struct{})
	reported := make(chan string, maxReasoningSummaryParts)
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		summaryTestRequest(t, r, true)
		w.Header().Set("Content-Type", "text/event-stream")
		summaryTestEvents(w,
			`{"type":"response.reasoning_summary_text.delta","item_id":"rs","summary_index":0,"delta":"partial"}`,
			`{"type":"response.reasoning_summary_part.added","item_id":"rs","summary_index":0,"part":{"type":"summary_text","text":"still partial"}}`,
			`{"type":"response.reasoning_text.done","item_id":"rs","summary_index":0,"text":"private"}`,
			`{"type":"response.function_call_arguments.done","item_id":"rs","summary_index":0,"text":"tool arguments"}`,
			`{"type":"response.output_item.done","item":{"id":"item-only","type":"reasoning","summary":[{"type":"summary_text","text":"item-only summary"}]}}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs","text":"missing index"}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":-1,"text":"negative index"}`,
			`{"type":"response.reasoning_summary_text.done","summary_index":0,"text":"missing ID"}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":0,"status":"incomplete","text":"interrupted"}`,
			`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":0,"part":{"type":"reasoning_text","text":"private under misleading event type"}}`,
			`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":0,"status":"incomplete","part":{"type":"summary_text","text":"interrupted part"}}`,
			`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":0,"part":{"type":"summary_text","text":123}}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":0,"text":"    public A\n\n    continued\n","encrypted_content":"opaque"}`,
			`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":0,"part":{"type":"summary_text","text":"duplicate of A"}}`,
		)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
			return
		}
		select {
		case <-allowTerminal:
		case <-r.Context().Done():
			return
		}
		summaryTestEvents(w,
			`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":1,"part":{"type":"summary_text","text":"public B"}}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":1,"text":"duplicate of B"}`,
			`{"type":"response.output_text.delta","delta":"partial answer"}`,
			`{"type":"response.completed","response":{"status":"completed","output":[
				{"type":"reasoning","id":"rs","status":"completed","encrypted_content":"opaque","content":[{"type":"summary_text","text":"not in summary"},{"type":"reasoning_text","text":"private"}],"summary":[{"type":"summary_text","text":"end duplicate A"},{"type":"summary_text","text":"end duplicate B"},{"type":"reasoning_text","text":"not a summary"},null,17,{"type":"summary_text","text":"end-only"}]},
				{"type":"reasoning","id":"other","summary":[{"type":"summary_text","text":"public A"}]},
				{"type":"reasoning","id":"incomplete","status":"incomplete","summary":[{"type":"summary_text","text":"interrupted item"}]},
				{"type":"analysis","id":"analysis","summary":[{"type":"summary_text","text":"private analysis"}]},
				{"type":"function_call_output","id":"tool-result","summary":[{"type":"summary_text","text":"tool result"}]},
				{"type":"message","role":"assistant","summary":[{"type":"summary_text","text":"not a reasoning item"}],"content":[{"type":"output_text","text":"final answer"}]}
			]}}`,
		)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = conversation.WithReasoningSummarySink(ctx, func(text string) { reported <- text })
	type result struct {
		text string
		err  error
	}
	finished := make(chan result, 1)
	go func() { text, err := summaryTestComplete(ctx, m); finished <- result{text, err} }()
	var got []string
	select {
	case first := <-reported:
		got = append(got, first)
	case r := <-finished:
		t.Fatalf("completed before summary: %q, %v", r.text, r.err)
	case <-ctx.Done():
		t.Fatal("no summary arrived before completion")
	}
	close(allowTerminal)
	r := <-finished
	close(reported)
	for text := range reported {
		got = append(got, text)
	}
	if want := []string{"item-only summary", "    public A\n\n    continued\n", "public B", "end-only", "public A"}; !slices.Equal(got, want) {
		t.Errorf("summaries = %q, want %q", got, want)
	}
	if r.err != nil || r.text != "final answer" {
		t.Fatalf("wrong completion: %q, %v", r.text, r.err)
	}
}

func TestReasoningSummaryDoesNotOptInWithoutSink(t *testing.T) {
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		summaryTestRequest(t, r, false)
		// Old non-SSE fallback remains compatible with interleaved summary events.
		w.Header().Set("Content-Type", "text/plain")
		summaryTestEvents(w, `{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":0,"text":"unsolicited"}`, summaryTestFinal)
	})
	if got, err := summaryTestComplete(t.Context(), m); err != nil || got != "final answer" {
		t.Fatalf("completion = %q, %v", got, err)
	}
}

func TestReasoningEffortWithAndWithoutSummary(t *testing.T) {
	for _, withSummary := range []bool{false, true} {
		t.Run(fmt.Sprintf("summary=%t", withSummary), func(t *testing.T) {
			var requests atomic.Int32
			fixture := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				want := map[string]string{"effort": " XHIGH "}
				if withSummary {
					want["summary"] = "auto"
				}
				var req struct{ Reasoning map[string]string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !reflect.DeepEqual(req.Reasoning, want) {
					t.Errorf("reasoning = %v, want %v (decode: %v)", req.Reasoning, want, err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				summaryTestEvents(w,
					`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":0,"text":"unsolicited"}`,
					summaryTestFinal)
			})
			m, err := NewModel(fixture.session, "test-model", "Test prompt", " XHIGH ")
			require.NoError(t, err)
			var parts []string
			ctx := t.Context()
			if withSummary {
				ctx = conversation.WithReasoningSummarySink(ctx, func(text string) { parts = append(parts, text) })
			}
			if got, err := summaryTestComplete(ctx, m); err != nil || got != "final answer" {
				t.Fatalf("completion = %q, %v", got, err)
			}
			if withSummary {
				require.Equal(t, []string{"unsolicited", "unsolicited"}, parts)
			} else {
				require.Empty(t, parts)
			}
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

func TestReasoningSummaryRejectionDoesNotRetry(t *testing.T) {
	const unsupported = `{"error":{"code":"unsupported_parameter","param":"reasoning.summary","message":"fixture rejection"}}`
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				summaryTestRequest(t, r, true)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if _, err := io.WriteString(w, unsupported); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
			})
			ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) { t.Errorf("unexpected summary %q", text) })
			got, err := summaryTestComplete(ctx, m)
			require.EqualError(t, err, fmt.Sprintf("Codex inference HTTP %d: %s", status, unsupported))
			require.Empty(t, got)
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

func TestReasoningSummaryDoesNotRetryAfterCommittedToolCalls(t *testing.T) {
	var requests atomic.Int32
	m := fixtureModel(t, func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1:
			summaryTestRequest(t, r, true)
			emitCompletion(w, functionCall("ok", "read_file", "{}"))
		case 2:
			summaryTestRequest(t, r, true)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			if _, err := fmt.Fprint(w, `{"error":{"code":"unsupported_parameter","param":"reasoning.summary"}}`); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		default:
			t.Error("unexpected retry")
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	runner := &countTool{}
	m.tools = runner
	ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) { t.Errorf("unexpected summary %q", text) })
	got, err := summaryTestComplete(ctx, m)
	if got != "" || err == nil || requests.Load() != 2 || runner.invocations.Load() != 1 {
		t.Fatalf("completion = %q, %v; requests = %d; executions = %d", got, err, requests.Load(), runner.invocations.Load())
	}
}

func TestReasoningSummaryRoundLimitsDoNotChangeFinalText(t *testing.T) {
	for _, tc := range []struct {
		name      string
		parts     []string
		wantParts int
		wantBytes int
	}{
		{name: "part cap", parts: slices.Repeat([]string{"x"}, maxReasoningSummaryParts+3), wantParts: maxReasoningSummaryParts, wantBytes: maxReasoningSummaryParts},
		{name: "byte cap", parts: []string{strings.Repeat("x", maxReasoningSummaryBytes+1), strings.Repeat("x", maxReasoningSummaryBytes-1), "longer than space left", "y", "z"}, wantParts: 2, wantBytes: maxReasoningSummaryBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body strings.Builder
			for i, part := range tc.parts {
				summaryTestEvents(&body, fmt.Sprintf(`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":%d,"text":%q}`, i, part))
			}
			summaryTestEvents(&body, summaryTestFinal)
			parts, bytes := 0, 0
			got, err := readCompletion(strings.NewReader(body.String()), responseOptions{reportSummary: func(text string) { parts++; bytes += len(text) }})
			if err != nil || got.text != "final answer" || parts != tc.wantParts || bytes != tc.wantBytes {
				t.Fatalf("completion = %q, %v; summaries = %d parts and %d bytes", got.text, err, parts, bytes)
			}
		})
	}
}

func TestResponsesFallbackWaitsForSuccessfulCompletion(t *testing.T) {
	const delta = `{"type":"response.reasoning_text.delta","delta":"fixture line"}`
	const message = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
	const opaque = `{"type":"reasoning","id":"r","summary":[],"encrypted_content":"opaque fixture"}`
	const end = `{"type":"response.completed","response":{"status":"completed","output":[` + opaque + `,` + message + `]}}`
	const summary = `{"type":"response.reasoning_summary_text.done","item_id":"r","summary_index":0,"text":"fixture summary"}`
	const both = `{"type":"response.output_item.done","item":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"A"},{"type":"summary_text","text":"B"}]}}`
	const extra = `{"type":"response.reasoning_summary_text.done","item_id":"r","summary_index":2,"text":"C"}`
	const replay = `{"type":"response.reasoning_summary_text.done","item_id":"r","summary_index":1,"text":"B"}`
	const first = `{"type":"response.reasoning_text.delta","item_id":"one","output_index":0,"content_index":0,"delta":"first line\n"}`
	const later = `{"type":"response.reasoning_text.done","item_id":"two","output_index":1,"content_index":0,"text":"second line"}`
	const nextPart = `{"type":"response.reasoning_text.done","item_id":"one","output_index":0,"content_index":1,"text":"second part"}`
	const partial = `{"type":"response.reasoning_text.delta","item_id":"one","delta":"fir"}`
	const whole = `{"type":"response.reasoning_text.done","item_id":"one","text":"first line"}`
	for _, tc := range []struct {
		name   string
		events []string
		want   []string
		fail   bool
	}{
		{"neither", []string{end}, nil, false},
		{"text only", []string{delta, end}, []string{"fixture line"}, false},
		{"late summary wins", []string{delta, summary, end}, []string{"fixture summary"}, false},
		{"interrupted", []string{delta}, nil, true},
		{"item done publishes every summary part", []string{both, end}, []string{"A", "B"}, false},
		{"mixed sources preserve parts and drop repeats", []string{both, replay, extra, both, end}, []string{"A", "B", "C"}, false},
		{"other item cannot replace first line", []string{first, later, end}, []string{"first line"}, false},
		{"other content part cannot replace first line", []string{first, nextPart, end}, []string{"first line"}, false},
		{"same part completed text replaces partial once", []string{partial, whole, whole, end}, []string{"first line"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body strings.Builder
			summaryTestEvents(&body, tc.events...)
			var got []string
			_, err := readCompletion(strings.NewReader(body.String()), responseOptions{reportSummary: func(s string) { got = append(got, s) }})
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}
