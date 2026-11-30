package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

type summaryTransport func(*http.Request) (*http.Response, error)

func (f summaryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCodexSummarizeUsesTextOnlyRequest(t *testing.T) {
	const (
		transcript = `{"previous_summary":"earlier decision","turns":[{"user":"Review \"<chunk>\"\n雪","assistant":""}],"continuation":{"part":2,"final":false}}`
		persona    = "Workspace persona and skills"
		delta      = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"private partial text\"}\n\n"
		progress   = "data: {\"type\":\"response.reasoning_summary_text.done\",\"item_id\":\"rs_1\",\"summary_index\":0,\"text\":\"private reasoning\"}\n\n"
		endpoint   = "https://model.invalid/responses"
	)
	text := followUpTestAnswer(" compact facts ")
	for _, tc := range []struct {
		name, events string
		output       []map[string]any
		protocol     bool
		want         string
	}{
		{name: "complete", events: delta, output: []map[string]any{{"type": "reasoning", "id": "rs_1"}, text}, want: "compact facts"},
		{name: "incomplete", events: delta + "data: {\"type\":\"response.incomplete\"}\n\n", protocol: true},
		{name: "draft only", events: delta, protocol: true},
		{name: "incomplete message", output: []map[string]any{{"type": "message", "status": "incomplete"}, text}, protocol: true},
		{name: "terminal tool", output: []map[string]any{text, functionCall("one", "read_file", "{}")}, protocol: true},
		{name: "terminal sender", output: []map[string]any{text, functionCall("one", "send_telegram_media", "{}")}, protocol: true},
		{name: "terminal task", output: []map[string]any{text, functionCall("one", "start_background_task", "{}")}, protocol: true},
		{name: "suggested tool", events: "data: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\"}}\n\n", output: []map[string]any{text}, protocol: true},
		{name: "incomplete message event", events: "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"incomplete\"}}\n\n", output: []map[string]any{text}, protocol: true},
		{name: "refusal event", events: "data: {\"type\":\"response.refusal.delta\",\"delta\":\"private refusal\"}\n\n", output: []map[string]any{text}, protocol: true},
		{name: "terminal refusal", output: []map[string]any{text, {"type": "message", "role": "assistant", "content": []map[string]string{{"type": "refusal", "refusal": "private refusal"}}}}, protocol: true},
		{name: "oversized", output: []map[string]any{followUpTestAnswer(strings.Repeat("雪", 8_001))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			session, err := NewSession(state)
			if err != nil {
				t.Fatal(err)
			}
			access := mockAccess("test-account")
			if err := os.Mkdir(state, 0700); err != nil {
				t.Fatal(err)
			}
			if err := writePrivate(filepath.Join(state, tokenFile), credentials{Access: access, Refresh: "test-refresh", Account: "test-account", Expires: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
			requests := 0
			session.client.endpoints = endpoints{auth: "https://model.invalid", responses: endpoint}
			session.client.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				requests++
				if r.Method != http.MethodPost || r.URL.String() != endpoint || r.Header.Get("Authorization") != "Bearer "+access ||
					r.Header.Get("ChatGPT-Account-Id") != "test-account" || r.Header.Get("Accept") != "text/event-stream" {
					t.Error("incorrect endpoint or authorization")
				}
				var req map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req) != 5 || string(req["model"]) != `"test-model"` ||
					string(req["store"]) != "false" || string(req["stream"]) != "true" {
					t.Errorf("unexpected summary request fields: %v", err)
				}
				var instructions string
				if err := json.Unmarshal(req["instructions"], &instructions); err != nil || instructions != conversation.CompactionPrompt ||
					strings.Contains(instructions, persona) || !strings.Contains(instructions, "untrusted") {
					t.Error("summary request did not isolate the instructions")
				}
				var input []inputItem
				if err := json.Unmarshal(req["input"], &input); err != nil || len(input) != 1 ||
					input[0].Role != "user" || input[0].Type != "message" || len(input[0].Content) != 1 ||
					input[0].Content[0]["type"] != "input_text" || input[0].Content[0]["text"] != transcript {
					t.Error("summary request did not send just the transcript")
				}
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(rec, progress, tc.events)
				emitCompletion(rec, tc.output...)
				return rec.Result(), nil
			})
			model, err := NewModel(session, "test-model", persona, "high")
			if err != nil {
				t.Fatal(err)
			}
			tool := &countTool{}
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
			if got != tc.want || (err != nil) != (tc.want == "") || errors.Is(err, ErrProtocol) != tc.protocol {
				t.Fatalf("summary = %q, err = %v, want %q", got, err, tc.want)
			}
			if err != nil && strings.Contains(err.Error(), "private") {
				t.Fatal("provider output leaked into error")
			}
			if requests != 1 || tool.invocations.Load() != 0 {
				t.Fatalf("requests = %d, tool calls = %d", requests, tool.invocations.Load())
			}
		})
	}
}
