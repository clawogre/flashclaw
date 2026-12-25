package model

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestChatReasoningProgressPrefersSummaryAndFallsBack(t *testing.T) {
	const key = "synthetic-inference-key"
	// One request has both fields; the next has only a long first line.
	line := strings.Repeat("界", 99) + "🙂"

	var progress []string
	round := 0
	client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		round++
		w := httptest.NewRecorder()
		switch round {
		case 1:
			assert.Equal(t, "/chat/completions", r.URL.Path)
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","reasoning_content":%q,"reasoning_summary":"fixture summary","content":"round text","tool_calls":[{"type":"function","id":"fixture","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, "\n \r\n"+line+"多\nsecond")
		case 2:
			// A summary wins even when reasoning text is also present.
			assert.Equal(t, []string{"fixture summary", "round text"}, progress)
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","reasoning":%q,"encrypted_content":"opaque","content":"final answer"},"finish_reason":"stop"}]}`, "\n"+line+"后\nnext line")
		default:
			t.Error("unexpected request")
			w.WriteHeader(http.StatusBadRequest)
		}
		return w.Result(), nil
	})}
	p, err := NewOpenAI("https://compatible.invalid", "fixture", key, "", client)
	require.NoError(t, err)
	tool := &openAIToolStub{}
	p.tools = tool
	ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) { progress = append(progress, text) })
	ctx = conversation.WithToolRoundTextSink(ctx, func(text string) { progress = append(progress, text) })
	reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "synthetic question"}})
	require.NoError(t, err)
	assert.Equal(t, "final answer", reply)
	assert.Equal(t, []string{"{}"}, tool.calls)
	assert.Equal(t, []string{"fixture summary", "round text", line + "…"}, progress)
}
