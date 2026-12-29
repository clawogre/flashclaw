package model

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

func TestOpenAIQuestionIsTerminal(t *testing.T) {
	const valid = `{"question":"Choose a plan","options":[{"text":"Fast","recommended":true},{"text":"Thorough"}],"mode":"single"}`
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
		{name: "unavailable", firstArgs: valid, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			question := fakeOpenAICall("question", tc.firstArgs)
			question.Function.Name = "ask_question"
			after := fakeOpenAICall("after", `{"q":"later"}`)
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
				want := []string{"lookup", "ask_question"}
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
						calls = append(calls, after)
					}
					body = strings.Replace(fakeOpenAIBatch(calls...), `"content":null`, `"content":"duplicate prose"`, 1)
				case 2:
					if tc.unavailable {
						require.Len(t, req.Messages, 5)
						rejected := req.Messages[4]
						require.Equal(t, "question", rejected.ToolCallID)
						require.NotNil(t, rejected.Content)
						require.Contains(t, *rejected.Content, "tool is not available")
						body = finalOpenAIResponse
						break
					}
					if tc.toolError == "" || len(req.Messages) != 6 {
						t.Fatalf("unexpected tool continuation: %+v", req.Messages)
					}
					if calls := req.Messages[2].ToolCalls; len(calls) != 3 || calls[1] != question {
						t.Fatalf("continuation lost the original question call: %+v", calls)
					}
					for i, want := range []struct{ id, output string }{
						{"before", tools.SkippedForTerminal}, {"question", tc.toolError}, {"after", tools.SkippedForTerminal},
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
			require.NoError(t, err)
			stub := &openAIToolStub{}
			p.tools = stub
			ctx := t.Context()
			ctx = conversation.WithFinalReplyPartsFilter(ctx, func(prefix, text string) string {
				if !tc.unavailable {
					t.Error("terminal question entered the final reply filter")
				}
				return prefix + text
			})
			staged := 0
			if !tc.unavailable {
				ctx = tools.WithTelegramQuestion(ctx, func(q tools.TelegramQuestion) string {
					staged++
					if q.Text != "Choose a plan" || q.Mode != tools.QuestionSingle || !slices.Equal(q.Options, []tools.QuestionOption{{Text: "Fast", Recommended: true}, {Text: "Thorough"}}) {
						t.Errorf("staged %+v", q)
					}
					return display
				})
			}
			got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "Plan this"}})
			if tc.unavailable {
				require.NoError(t, err)
				require.Equal(t, "plain answer", got)
				require.Equal(t, 2, requests)
				require.Zero(t, staged)
				require.Equal(t, []string{"{}"}, stub.calls)
				return
			}
			require.Empty(t, stub.calls, "a sibling tool executed")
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
