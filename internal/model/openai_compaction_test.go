package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

type summaryTransport func(*http.Request) (*http.Response, error)

func (f summaryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOpenAISummarizeUsesTextOnlyRequest(t *testing.T) {
	const transcript = `{"previous_summary":"earlier decision","turns":[{"user":"Review \"<chunk>\"\n雪","assistant":""}],"continuation":{"part":2,"final":false}}`
	const output = `"role":"assistant","content":"private output marker"`
	call := `"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]`
	for _, tc := range []struct {
		name, message, finish string
		want                  string
	}{
		{name: "complete", message: `"role":"assistant","content":" compact facts ","refusal":null,"tool_calls":[]`, finish: "stop", want: "compact facts"},
		{name: "length", message: output, finish: "length"},
		{name: "filtered", message: output, finish: "content_filter"},
		{name: "missing finish", message: output},
		{name: "unexpected tool finish", message: output, finish: "tool_calls"},
		{name: "unexpected tool call", message: output + "," + call, finish: "stop"},
		{name: "telegram sender call", message: output + "," + strings.Replace(call, "lookup", "send_telegram_media", 1), finish: "stop"},
		{name: "background task call", message: output + "," + strings.Replace(call, "lookup", "start_background_task", 1), finish: "stop"},
		{name: "legacy function", message: output + `,"function_call":{"name":"lookup","arguments":"{}"}`, finish: "stop"},
		{name: "refusal", message: output + `,"refusal":"private refusal marker"`, finish: "stop"},
		{name: "oversized", message: `"role":"assistant","content":"` + strings.Repeat("雪", 8_001) + `"`, finish: "stop"},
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
				if err := json.Unmarshal(req["messages"], &messages); err != nil || len(messages) != 2 ||
					messages[0] != (conversation.Message{Role: "system", Content: conversation.CompactionPrompt}) ||
					messages[1] != (conversation.Message{Role: "user", Content: transcript}) ||
					strings.Contains(messages[0].Content, testPrompt) || !strings.Contains(messages[0].Content, "untrusted") {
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
			if err != nil {
				t.Fatal(err)
			}
			tool := &openAIToolStub{}
			model.tools = tool
			ctx := conversation.WithFollowUpSource(t.Context(), func() ([]string, error) {
				t.Error("summary request polled follow-ups")
				return nil, nil
			})
			ctx = conversation.WithReasoningSummarySink(ctx, func(string) { t.Error("summary request reported reasoning") })
			ctx = conversation.WithCompactionObserver(ctx, func(conversation.CompactionProgress) {
				t.Error("single summary request reported session-level compaction progress")
			})
			ctx = tools.WithActivitySink(ctx, func(string, string) { t.Error("summary request reported tool activity") })
			ctx = tools.WithTelegramMediaSender(ctx, func(context.Context, tools.TelegramMediaArgs) (int, error) {
				t.Error("summary request invoked the Telegram sender")
				return 0, nil
			})
			ctx = tasks.WithStarter(ctx, func(context.Context, tasks.Spec) (int64, error) {
				t.Error("summary request registered a background task")
				return 0, nil
			})
			got, err := model.Summarize(ctx, transcript)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("summary = %q, err = %v, want %q", got, err, tc.want)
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
