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

func TestChatReasoningProgressIgnoresUnconfirmedProviderFields(t *testing.T) {
	const key = "synthetic-inference-key"
	// A long reasoning_content proves the field is ignored wholesale rather than
	// truncated: neither backend has a confirmed user-displayable summary contract.
	line := strings.Repeat("界", 99) + "🙂"
	for _, backend := range []string{"ark-agent-plan", "openai-compatible"} {
		t.Run(backend, func(t *testing.T) {
			var progress []string
			var p *OpenAI
			var err error
			round := 0
			client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				round++
				w := httptest.NewRecorder()
				switch round {
				case 1:
					if backend == "ark-agent-plan" {
						assert.Equal(t, "/api/plan/v3/chat/completions", r.URL.Path)
					}
					_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","reasoning_content":%q,"summary":"unverified","content":"round text","tool_calls":[{"type":"function","id":"fixture","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, "\n \r\n"+line+"多\nsecond")
				case 2:
					// Only the tool round text is public; no reasoning entry yet.
					assert.Equal(t, []string{"round text"}, progress)
					_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","reasoning_content":" \n\t","reasoning":"unverified","encrypted_content":"opaque","content":"final answer"},"finish_reason":"stop"}]}`)
				default:
					t.Error("unexpected request")
					w.WriteHeader(http.StatusBadRequest)
				}
				return w.Result(), nil
			})}
			if backend == "ark-agent-plan" {
				p, err = NewArkPlanInference("fixture", key, "", client)
			} else {
				p, err = NewOpenAI("https://compatible.invalid", "fixture", key, "", client)
			}
			require.NoError(t, err)
			tool := &openAIToolStub{}
			p.tools = tool
			ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) { progress = append(progress, text) })
			ctx = conversation.WithToolRoundTextSink(ctx, func(text string) { progress = append(progress, text) })
			reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "synthetic question"}})
			require.NoError(t, err)
			assert.Equal(t, "final answer", reply)
			assert.Equal(t, []string{"{}"}, tool.calls)
			// reasoning_content/summary are not a confirmed public contract for
			// either endpoint, so only the tool round text reaches the display.
			assert.Equal(t, []string{"round text"}, progress)
			assert.NotContains(t, strings.Join(progress, ""), line)
		})
	}
}
