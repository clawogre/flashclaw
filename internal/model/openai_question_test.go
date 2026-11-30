package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func TestOpenAIQuestionIsTerminal(t *testing.T) {
	const valid = `{"question":"Choose a plan","options":["Fast","Thorough"],"mode":"single"}`
	const display = "Choose a plan\n\n1. Fast\n2. Thorough"
	for _, tc := range []struct {
		name, firstArgs, toolError string
		wantErr                    error
		unavailable                bool
	}{
		{name: "mixed batch", firstArgs: valid},
		{name: "invalid argument JSON", firstArgs: `{"question":`, wantErr: errInvalidOpenAIToolCall},
		{name: "non-object arguments", firstArgs: `[]`, wantErr: errInvalidOpenAIToolCall},
		{name: "invalid options then correction", firstArgs: `{"question":"Choose a plan","options":["Fast"],"mode":"single"}`, toolError: "provide 2 to 8 options"},
		{name: "unavailable", firstArgs: valid, wantErr: errInvalidOpenAIToolCall, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			question := fakeOpenAICall("question", tc.firstArgs)
			question.Function.Name = "ask_question"
			media := fakeOpenAICall("upload", `{"kind":"document","path":"media/outbound/example"}`)
			media.Function.Name = "send_telegram_media"
			corrected := fakeOpenAICall("corrected", valid)
			corrected.Function.Name = "ask_question"
			requests := 0
			client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req openAIRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				var names []string
				for _, tool := range req.Tools {
					names = append(names, tool.Function.Name)
				}
				want := []string{"lookup", "send_telegram_media", "ask_question"}
				if tc.unavailable {
					want = want[:1]
				}
				if !slices.Equal(names, want) {
					t.Fatalf("advertised %v, want %v", names, want)
				}
				requests++
				var body string
				switch requests {
				case 1:
					calls := []openAIToolCall{fakeOpenAICall("before", `{}`), question}
					if !tc.unavailable {
						calls = append(calls, media)
					}
					body = strings.Replace(fakeOpenAIBatch(calls...), `"content":null`, `"content":"duplicate prose"`, 1)
				case 2:
					if tc.toolError == "" || len(req.Messages) != 6 {
						t.Fatalf("unexpected tool continuation: %+v", req.Messages)
					}
					if calls := req.Messages[2].ToolCalls; len(calls) != 3 || calls[1] != question {
						t.Fatalf("continuation lost the original question call: %+v", calls)
					}
					for i, want := range []struct{ id, output string }{
						{"before", tools.SkippedForTerminal}, {"question", tc.toolError}, {"upload", tools.SkippedForTerminal},
					} {
						got := req.Messages[3+i]
						if got.Role != "tool" || got.ToolCallID != want.id || got.Content == nil || !strings.Contains(*got.Content, want.output) {
							t.Errorf("unexpected tool result %d: %+v", i, got)
						}
					}
					body = fakeOpenAIBatch(corrected)
				default:
					t.Fatal("a staged question caused another model request")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			p, err := NewOpenAI("https://model.invalid/v1", "test-model", "fake-key", testPrompt, client)
			if err != nil {
				t.Fatal(err)
			}
			stub := &openAIToolStub{}
			p.tools = stub
			ctx := t.Context()
			staged, uploads := 0, 0
			if !tc.unavailable {
				ctx = tools.WithTelegramMediaSender(ctx, func(context.Context, tools.TelegramMediaArgs) (int, error) {
					uploads++
					return 1, nil
				})
				ctx = tools.WithTelegramQuestion(ctx, func(q tools.TelegramQuestion) string {
					staged++
					if q.Text != "Choose a plan" || q.Mode != tools.QuestionSingle || !slices.Equal(q.Options, []string{"Fast", "Thorough"}) {
						t.Errorf("staged %+v", q)
					}
					return display
				})
			}
			got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "Plan this"}})
			if uploads != 0 || len(stub.calls) != 0 {
				t.Fatal("a sibling tool executed")
			}
			if tc.wantErr != nil {
				if got != "" || !errors.Is(err, tc.wantErr) || requests != 1 || staged != 0 {
					t.Fatalf("reply=%q err=%v requests=%d staged=%d, want only %v", got, err, requests, staged, tc.wantErr)
				}
				return
			}
			wantRequests := 1
			if tc.toolError != "" {
				wantRequests++
			}
			if got != display || err != nil || requests != wantRequests || staged != 1 {
				t.Fatalf("reply=%q err=%v requests=%d staged=%d", got, err, requests, staged)
			}
		})
	}
}
