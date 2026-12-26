package model

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestOpenAIFiltersOnlyAcceptedFinalAssistantReply(t *testing.T) {
	const raw = "Here is the report.\n\n" + `<!-- flashclaw:attach {"kind":"document","path":"media/outbound/report.txt"} -->`
	const filtered = "Here is the report."
	for _, tc := range []struct {
		name, role, finish, other string
		accepted                  bool
	}{
		{name: "final", role: "assistant", finish: "stop", accepted: true},
		{name: "explicit final", role: "assistant", finish: "stop", other: `,"phase":"final_answer","refusal":""`, accepted: true},
		{name: "commentary", role: "assistant", finish: "stop", other: `,"phase":"commentary"`},
		{name: "refusal", role: "assistant", finish: "stop", other: `,"refusal":"Refused"`},
		{name: "truncated", role: "assistant", finish: "length"},
		{name: "filtered", role: "assistant", finish: "content_filter"},
		{name: "tool result", role: "tool", finish: "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				body := fmt.Sprintf(`{"choices":[{"message":{"role":%q,"content":%q%s},"finish_reason":%q}]}`, tc.role, raw, tc.other, tc.finish)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			p, err := NewOpenAI("https://model.invalid", "test-model", "test-key", testPrompt, client)
			require.NoError(t, err)
			p.tools = &openAIToolStub{}
			calls := 0
			ctx := conversation.WithFinalReplyPartsFilter(t.Context(), func(prefix, text string) string {
				if text == "" {
					return prefix
				}
				calls++
				if prefix != "" || text != raw {
					t.Errorf("filter got %q, want final assistant text", text)
				}
				return filtered
			})
			want, wantCalls := raw, 0
			if tc.accepted {
				want, wantCalls = filtered, 1
			}
			got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
			if err != nil || got != want || calls != wantCalls {
				t.Fatalf("completion = %q, %v, filter called %d times, want %q and %d", got, err, calls, want, wantCalls)
			}
		})
	}
}
