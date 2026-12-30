package codex

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
)

func TestAProxyPublicReasoningSummary(t *testing.T) {
	const rejected = `{"error":{"code":"unsupported_parameter","param":"reasoning.summary"}}`
	for _, tc := range []struct {
		name       string
		withSink   bool
		rejectAuto bool
	}{
		{name: "without progress sink"},
		{name: "with progress sink", withSink: true},
		{name: "explicit parameter rejection", withSink: true, rejectAuto: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, err := NewAProxy("http://127.0.0.1:12345/v1", "")
			require.NoError(t, err)
			m, err := proxy.NewModel("fixture-model", "Test instructions", "max")
			require.NoError(t, err)
			requests := 0
			proxy.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				requests++
				var req struct{ Reasoning map[string]string }
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				want := map[string]string{"effort": "max"}
				if tc.withSink {
					want["summary"] = "auto"
				}
				assert.Equal(t, want, req.Reasoning)
				w := httptest.NewRecorder()
				if tc.rejectAuto {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, err := io.WriteString(w, rejected)
					require.NoError(t, err)
					return w.Result(), nil
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if req.Reasoning["summary"] == "auto" {
					summaryTestEvents(w,
						`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":0,"text":"public fixture"}`,
						`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":0,"part":{"type":"summary_text","text":"public fixture"}}`,
					)
				}
				emitCompletion(w, followUpTestAnswer("fixture answer"))
				return w.Result(), nil
			})

			var summaries []string
			ctx := t.Context()
			if tc.withSink {
				ctx = conversation.WithReasoningSummarySink(ctx, func(text string) { summaries = append(summaries, text) })
			}
			got, err := summaryTestComplete(ctx, m)
			assert.Equal(t, 1, requests)
			if tc.rejectAuto {
				require.EqualError(t, err, "a-proxy inference HTTP 400")
				original, state := model.ProviderOriginal(err)
				assert.Equal(t, model.ProviderOriginalComplete, state)
				assert.Equal(t, rejected, original)
				assert.Empty(t, got)
				assert.Empty(t, summaries)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "fixture answer", got)
			if tc.withSink {
				assert.Equal(t, []string{"public fixture"}, summaries)
			} else {
				assert.Empty(t, summaries)
			}
		})
	}
}
