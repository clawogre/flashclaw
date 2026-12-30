package codex

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestArkResponsesRoundTrip(t *testing.T) {
	ctx := t.Context()
	key := conversation.Key{ChatID: 22}
	_, ch := storetest.Open(t, t.TempDir())
	images := storetest.Bind(t, ch, storetest.TelegramIdentity(key), key).Images
	var fixture bytes.Buffer
	require.NoError(t, png.Encode(&fixture, image.NewGray(image.Rect(0, 0, 4, 4))))
	id, err := images.Put(ctx, &fixture)
	require.NoError(t, err)
	ctx = conversation.WithImageStore(ctx, images)
	var public []string
	ctx = conversation.WithReasoningSummarySink(ctx, func(s string) { public = append(public, s) })
	p, err := NewArkPlanModel("fixture-model", "chat instructions", "max", "fixture-plan-key")
	require.NoError(t, err)
	tool := new(countTool)
	p.tools = tool
	line := strings.Repeat("山🙂", 50)
	round := 0
	p.endpoint.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		round++
		require.Equal(t, "https://ark.cn-beijing.volces.com/api/plan/v3/responses", r.URL.String())
		require.Equal(t, "Bearer fixture-plan-key", r.Header.Get("Authorization"))
		require.Empty(t, r.Header.Get("ChatGPT-Account-Id"))
		require.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		var req struct {
			Model, Instructions string
			Reasoning           map[string]string
			Input               json.RawMessage
			Tools               []json.RawMessage
			Stream              bool
			Store               *bool
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		require.Equal(t, "fixture-model", req.Model)
		require.Equal(t, "max", req.Reasoning["effort"])
		require.True(t, req.Stream)
		require.NotNil(t, req.Store)
		require.False(t, *req.Store)
		w := httptest.NewRecorder()
		switch round {
		case 1:
			require.NotEmpty(t, req.Tools)
			require.Contains(t, string(req.Input), "data:image/png;base64,")
			require.Equal(t, "auto", req.Reasoning["summary"])
			emitCompletion(w, map[string]any{"type": "reasoning", "id": "r1", "summary": []any{}, "content": []map[string]string{{"type": "reasoning_text", "text": "\n \r\n" + line + "后\n第二行"}}, "encrypted_content": "opaque-fixture"}, functionCall("one", "read_file", "{}"))
		case 2:
			require.Equal(t, []string{line + "…"}, public)
			require.Contains(t, string(req.Input), `"type":"function_call_output"`)
			require.Contains(t, string(req.Input), `"call_id":"one"`)
			require.Contains(t, string(req.Input), "opaque-fixture")
			require.NotContains(t, string(req.Input), line)
			w.Header().Set("Content-Type", "text/event-stream")
			summaryTestEvents(w, `{"type":"response.reasoning_text.delta","item_id":"r2","delta":"unused fixture"}`)
			emitCompletion(w, map[string]any{"type": "reasoning", "id": "r2", "summary": []map[string]string{{"type": "summary_text", "text": "public fixture"}}}, followUpTestAnswer("done"))
		case 3, 4:
			require.Empty(t, req.Tools)
			require.Contains(t, string(req.Input), "data:image/png;base64,")
			require.NotContains(t, req.Reasoning, "summary")
			emitCompletion(w, followUpTestAnswer("fixture facts"))
		default:
			t.Fatalf("unexpected inference request %d", round)
		}
		return w.Result(), nil
	})
	got, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "read fixture", ImageIDs: []string{id}}})
	require.NoError(t, err)
	require.Equal(t, "done", got)
	require.Equal(t, []string{line + "…", "public fixture"}, public)
	require.EqualValues(t, 1, tool.invocations.Load())
	got, err = p.SummarizeWithImages(ctx, "compact", []string{id})
	require.NoError(t, err)
	require.Equal(t, "fixture facts", got)
	got, err = p.SummarizeDailyMemory(ctx, "extract", []string{id})
	require.NoError(t, err)
	require.Equal(t, "fixture facts", got)
	require.Equal(t, 4, round)
}

func TestArkResponsesPreservesFailure(t *testing.T) {
	for _, tc := range []struct {
		name, original, reason string
	}{
		{name: "invalid tool arguments envelope", reason: "tool_call_invalid"},
		{name: "stream failure", original: "  upstream failure\r\n原因 🧪  ", reason: "sse_response_failed"},
		{name: "HTTP failure", original: "  {\"error\":{\"message\":\"fixture\"}}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewArkPlanModel("fixture-model", "", "", "fixture-plan-key")
			require.NoError(t, err)
			tool := new(countTool)
			p.tools = tool
			p.endpoint.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				w := httptest.NewRecorder()
				switch tc.name {
				case "invalid tool arguments envelope":
					emitCompletion(w, functionCall("one", "read_file", "[]"))
				case "stream failure":
					event, err := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{
						"error": map[string]string{"message": tc.original}, "encrypted_content": "opaque-fixture",
					}})
					require.NoError(t, err)
					w.Header().Set("Content-Type", "text/event-stream")
					summaryTestEvents(w, string(event))
				default:
					w.WriteHeader(http.StatusBadGateway)
					_, err := w.Write([]byte(tc.original))
					require.NoError(t, err)
				}
				return w.Result(), nil
			})
			_, err = p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
			require.Error(t, err)
			require.Equal(t, tc.reason, ProtocolReason(err))
			require.Zero(t, tool.invocations.Load())
			if tc.reason != "" {
				require.ErrorIs(t, err, ErrProtocol)
				require.ErrorIs(t, err, ErrArkPlanProtocol)
				require.NotContains(t, err.Error(), "Codex")
			}
			original, state := model.ProviderOriginal(err)
			require.Equal(t, tc.original, original)
			if tc.original != "" {
				require.Equal(t, model.ProviderOriginalComplete, state)
				require.NotContains(t, err.Error(), tc.original)
			}
			require.NotContains(t, err.Error(), "opaque-fixture")
		})
	}
}
