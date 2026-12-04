package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

type summaryTransport func(*http.Request) (*http.Response, error)

func (f summaryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOpenAISummarizeUsesTextOnlyRequest(t *testing.T) {
	const transcript = `{"previous_summary":"earlier decision","turns":[
		{"user":"Use gh to create the issue.","assistant":"","unfinished":true,"tool_history":"[{\"role\":\"tool\",\"content\":\"gh issue create: EOF\"},{\"role\":\"tool\",\"content\":\"gh api: read request succeeded\"}]"},
		{"user":"Review \"<chunk>\"\n雪","assistant":"","unfinished":true}
	]}`
	const handoff = "The user required gh. gh issue create returned EOF, so issue creation is unverified. The separate gh api read succeeded."
	const output = `"role":"assistant","content":"private output marker"`
	longSummary := strings.Repeat("雪", 32_001)
	call := `"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`
	for _, tc := range []struct {
		name, message, finish string
		want                  string
		memory                bool
	}{
		{name: "complete", message: `"role":"assistant","content":` + fmt.Sprintf("%q", " "+handoff+" ") + `,"refusal":null,"tool_calls":[]`, finish: "stop", want: handoff},
		{name: "length", message: output, finish: "length"},
		{name: "filtered", message: output, finish: "content_filter"},
		{name: "missing finish", message: output},
		{name: "unexpected tool finish", message: output, finish: "tool_calls"},
		{name: "unexpected tool call", message: output + "," + call, finish: "stop"},
		{name: "telegram sender call", message: output + "," + strings.Replace(call, "lookup", "send_telegram_media", 1), finish: "stop"},
		{name: "legacy function", message: output + `,"function_call":{"name":"lookup","arguments":"{}"}`, finish: "stop"},
		{name: "refusal", message: output + `,"refusal":"private refusal marker"`, finish: "stop"},
		{name: "long complete handoff", message: `"role":"assistant","content":"` + longSummary + `"`, finish: "stop", want: longSummary},
		{name: "memory over budget", memory: true, message: `"role":"assistant","content":"` + strings.Repeat("雪", 8_001) + `"`, finish: "stop"},
		{name: "empty", message: `"role":"assistant","content":" "`, finish: "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			httpClient := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				requests++
				if r.Method != http.MethodPost || r.URL.String() != "https://model.invalid/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer fake-key" {
					t.Error("incorrect endpoint or authorization")
				}
				var req map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req) != 2 || string(req["model"]) != `"test-model"` {
					t.Errorf("unexpected summary request fields: %v", err)
				}
				var messages []conversation.Message
				prompt := conversation.CompactionPrompt
				if tc.memory {
					prompt = conversation.MemorySummaryPrompt
				}
				if err := json.Unmarshal(req["messages"], &messages); err != nil || len(messages) != 2 ||
					!reflect.DeepEqual(messages[0], conversation.Message{Role: "system", Content: prompt}) ||
					!reflect.DeepEqual(messages[1], conversation.Message{Role: "user", Content: transcript}) ||
					strings.Contains(messages[0].Content, testPrompt) || (!tc.memory && !strings.Contains(messages[0].Content, "untrusted")) {
					t.Error("summary request did not isolate the prompt and transcript")
				}
				finish := ""
				if tc.finish != "" {
					finish = fmt.Sprintf(`,"finish_reason":%q`, tc.finish)
				}
				body := fmt.Sprintf(`{"choices":[{"message":{%s}%s}]}`, tc.message, finish)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			model, err := NewOpenAI("https://model.invalid/v1", "test-model", "fake-key", testPrompt, httpClient)
			require.NoError(t, err)
			tool := &openAIToolStub{}
			model.tools = tool
			ctx := conversation.WithFollowUpSource(t.Context(), func() ([]string, error) {
				t.Error("summary request polled follow-ups")
				return nil, nil
			})
			ctx = conversation.WithReasoningSummarySink(ctx, func(string) { t.Error("summary request reported reasoning") })
			ctx = conversation.WithToolRoundTextSink(ctx, func(string) { t.Error("summary request reported tool round text") })
			ctx = conversation.WithCompactionObserver(ctx, func(conversation.CompactionProgress) {
				t.Error("single summary request reported session-level compaction progress")
			})
			ctx = tools.WithActivitySink(ctx, func(string, string) { t.Error("summary request reported tool activity") })
			ctx = conversation.WithFinalReplyFilter(ctx, func(text string) string {
				t.Error("summary request invoked the final reply filter")
				return text
			})
			ctx = tools.WithTelegramWait(ctx, func(context.Context) tools.WaitReason {
				t.Error("summary request invoked wait_for")
				return tools.WaitFollowUp
			})
			summarize := model.Summarize
			if tc.memory {
				summarize = func(ctx context.Context, input string) (string, error) {
					return model.SummarizeMemory(ctx, "week", input)
				}
			}
			got, err := summarize(ctx, transcript)
			if tc.memory {
				require.ErrorContains(t, err, "exceeds estimated token budget")
			}
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("wrong summary (got %d bytes, want %d), err = %v", len(got), len(tc.want), err)
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatal("provider output leaked into error")
			}
			if requests != 1 || len(tool.calls) != 0 {
				t.Fatalf("requests = %d, tool calls = %d", requests, len(tool.calls))
			}
		})
	}
}

func TestOpenAISummarizeReportsExplicitInputOverflow(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		tooLarge   bool
	}{
		{"context limit", `{"error":{"code":"context_length_exceeded","message":"private diagnostic"}}`, http.StatusBadRequest, true},
		{"request body limit", `private diagnostic`, http.StatusRequestEntityTooLarge, true},
		{"generic bad request", `{"error":{"code":"invalid_request","message":"private diagnostic mentions context_length_exceeded"}}`, http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			p, err := NewOpenAI("https://model.invalid/v1", "test-model", "fake-key", testPrompt, client)
			require.NoError(t, err)
			got, err := p.Summarize(t.Context(), `{"turns":[{"user":"the full transcript"}]}`)
			if got != "" || err == nil || errors.Is(err, conversation.ErrCompactionInputTooLarge) != tc.tooLarge ||
				!strings.HasSuffix(err.Error(), ": "+tc.body) || calls != 1 {
				t.Fatalf("summary=%q, err=%v, calls=%d", got, err, calls)
			}
		})
	}
}
