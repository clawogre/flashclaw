package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/vision"
)

const localTestModelID = "Fixture[Chat]"

func mockLocalModel(t *testing.T, handler http.HandlerFunc) *Model {
	t.Helper()
	proxy, err := NewLocalProxy("")
	require.NoError(t, err)
	proxy.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		assert.Equal(t, defaultLocalBaseURL+"/responses", r.URL.String())
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
		for _, key := range []string{"Authorization", "ChatGPT-Account-Id", "OpenAI-Beta", "session-id", turnStateHeader, "originator"} {
			assert.Empty(t, r.Header.Values(key), key)
		}
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})
	m, err := proxy.NewModel(localTestModelID, "Test instructions", "")
	require.NoError(t, err)
	return m
}

func TestLocalProxyURL(t *testing.T) {
	for _, base := range []string{"", "http://127.0.0.1:8321/v1", "http://127.8.9.10/v1", "http://[::1]:12345/v1/"} {
		t.Run("valid "+base, func(t *testing.T) {
			p, err := NewLocalProxy(base)
			require.NoError(t, err)
			assert.Nil(t, p.http.Transport.(*http.Transport).Proxy)
		})
	}
	for _, base := range []string{
		"http://localhost:8321/v1", "http://192.0.2.1/v1", "http://2130706433/v1", "http://127.1/v1",
		"http://127.0.0.1:/v1", "http://127.0.0.1:99999/v1", "http://127.0.0.1:0/v1", "http://[127.0.0.1]/v1",
		"http://[::1%25lo]:12345/v1", "http://::1/v1", "http://fake@127.0.0.1/v1", "http://127.0.0.1/v1?",
		"http://127.0.0.1/v1#", "http://127.0.0.1/v%31", "http://127.0.0.1/v2", "http://127.0.0.1",
		" https://127.0.0.1/v1", "https://127.0.0.1/v1",
	} {
		t.Run("invalid "+base, func(t *testing.T) {
			_, err := NewLocalProxy(base)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), base)
		})
	}
}

func TestLocalProxyExplicitToolReplay(t *testing.T) {
	const callID = "Call[Exact]"
	const historyID = "History[Exact]"
	const firstSummary = "    Checking the fixture\n\n  Before the tool\n"
	const nextSummary = "Checked the tool result"
	var timeline []string
	requests := 0
	m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		var req map[string]json.RawMessage
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Len(t, req, 7)
		assert.JSONEq(t, `"Fixture[Chat]"`, string(req["model"]))
		assert.JSONEq(t, `true`, string(req["stream"]))
		assert.JSONEq(t, `"Test instructions"`, string(req["instructions"]))
		assert.JSONEq(t, `"auto"`, string(req["tool_choice"]))
		assert.JSONEq(t, `{"effort":"low"}`, string(req["reasoning"]))
		assert.Contains(t, string(req["tools"]), `"type":"function"`)
		var input []map[string]any
		require.NoError(t, json.Unmarshal(req["input"], &input))
		require.GreaterOrEqual(t, len(input), 3)
		assert.Equal(t, "function_call", input[0]["type"])
		assert.Equal(t, historyID, input[0]["call_id"])
		assert.Equal(t, map[string]any{"type": "function_call_output", "call_id": historyID, "output": "previous result"}, input[1])
		assert.Equal(t, "user", input[2]["role"])
		if requests == 1 {
			require.Len(t, input, 3)
			w.Header().Set("Content-Type", "text/event-stream")
			summaryTestEvents(w,
				fmt.Sprintf(`{"type":"response.reasoning_summary_text.done","item_id":"rs_1","summary_index":0,"text":%q}`, firstSummary),
				`{"type":"response.reasoning_summary_part.done","item_id":"rs_1","summary_index":0,"part":{"type":"summary_text","text":"duplicate event"}}`,
			)
			emitCompletion(w, map[string]any{"type": "reasoning", "id": "rs_1", "encrypted_content": "opaque",
				"summary": []map[string]string{{"type": "summary_text", "text": "duplicate completion part"}}},
				followUpTestAnswer("Checking"), functionCall(callID, "read_file", `{"path":"fixture.txt"}`))
			return
		}
		require.Len(t, input, 6)
		assert.Equal(t, "assistant", input[3]["role"])
		assert.Equal(t, "function_call", input[4]["type"])
		assert.Equal(t, callID, input[4]["call_id"])
		assert.NotContains(t, input[4], "id")
		assert.Equal(t, map[string]any{"type": "function_call_output", "call_id": callID, "output": "fixture result"}, input[5])
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"Final reply\"}\n\n")
		assert.NoError(t, err)
		// The proxy may supply a part only in the completed output. Reusing
		// the same item ID in another request must not suppress that part.
		emitCompletion(w, map[string]any{"type": "reasoning", "id": "rs_1",
			"summary": []map[string]string{{"type": "summary_text", "text": nextSummary}}})
	})
	m.reasoningEffort = "low"
	m.tools = followUpTestTool(func(_ context.Context, name, args string) string {
		timeline = append(timeline, "tool:"+name)
		assert.Equal(t, "read_file", name)
		assert.JSONEq(t, `{"path":"fixture.txt"}`, args)
		return "fixture result"
	})
	ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) {
		timeline = append(timeline, text)
	})
	previous := "previous result"
	reply, err := m.Complete(ctx, []conversation.Message{
		{Role: "assistant", ToolRound: &conversation.ToolRound{Calls: []conversation.RecordedToolCall{{
			ID: historyID, Name: "read_file", Arguments: "{}",
			Result: &previous,
		}}}},
		{Role: "user", Content: "test"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Final reply", reply)
	assert.Equal(t, 2, requests)
	assert.Equal(t, []string{firstSummary, "tool:read_file", nextSummary}, timeline)
}

func TestLocalProxyShowsExplicitTextWithoutSummary(t *testing.T) {
	m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
		var req map[string]json.RawMessage
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.NotContains(t, req, "reasoning")
		w.Header().Set("Content-Type", "text/event-stream")
		summaryTestEvents(w,
			`{"type":"response.reasoning_summary_text.delta","item_id":"rs","summary_index":0,"delta":"unfinished"}`,
			`{"type":"response.reasoning_summary_text.done","item_id":"rs","summary_index":0,"text":" \n\t"}`,
			`{"type":"response.reasoning_text.done","item_id":"rs","text":"fixture progress"}`,
			`{"type":"response.reasoning_summary_part.done","item_id":"rs","summary_index":1,"part":{"type":"reasoning_text","text":"not public"}}`,
			`{"type":"response.function_call_arguments.done","item_id":"tool","arguments":"not a summary"}`,
		)
		emitCompletion(w,
			map[string]any{"type": "reasoning", "id": "rs", "encrypted_content": "opaque",
				"reasoning_content": "unverified alias",
				"summary":           []map[string]string{{"type": "reasoning_text", "text": "not public"}}},
			followUpTestAnswer("Final reply"))
	})
	var summaries []string
	ctx := conversation.WithReasoningSummarySink(t.Context(), func(text string) { summaries = append(summaries, text) })
	reply, err := summaryTestComplete(ctx, m)
	require.NoError(t, err)
	assert.Equal(t, "Final reply", reply)
	assert.Equal(t, []string{"fixture progress"}, summaries)
}

func TestLocalProxyStreamRequiresCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"failed", `{"type":"response.failed","response":{"error":{"message":"private fixture"}}}`, http.StatusOK},
		{"incomplete", `{"type":"response.incomplete"}`, http.StatusOK},
		{"truncated", `{"type":"response.output_text.delta","delta":"private fixture"}`, http.StatusOK},
		{"done alias", `{"type":"response.done","response":{"status":"completed"}}`, http.StatusOK},
		{"invalid terminal status", `{"type":"response.completed"}`, http.StatusOK},
		{"unauthorized", `{"error":{"code":"invalid_api_key","message":"private fixture"}}`, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, err := fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", tc.body)
					assert.NoError(t, err)
				} else {
					_, err := fmt.Fprint(w, tc.body)
					assert.NoError(t, err)
				}
			})
			reply, err := summaryTestComplete(t.Context(), m)
			require.Error(t, err)
			assert.Empty(t, reply)
			if tc.status == http.StatusOK {
				assert.ErrorIs(t, err, ErrLocalProxyProtocol)
			}
			assert.NotErrorIs(t, err, ErrLoginRequired)
			assert.NotContains(t, err.Error(), "private fixture")
		})
	}
}

func TestLocalProxyRedirects(t *testing.T) {
	for _, location := range []string{"http://127.0.0.1:9999/v1/responses", "http://remote.invalid/v1/responses"} {
		t.Run(location, func(t *testing.T) {
			requests := 0
			m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusTemporaryRedirect)
			})
			_, err := summaryTestComplete(t.Context(), m)
			require.ErrorContains(t, err, "HTTP 307")
			assert.Equal(t, 1, requests)
			assert.NotContains(t, err.Error(), location)
		})
	}
}

func TestLocalProxyCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		assert.ErrorIs(t, r.Context().Err(), context.Canceled)
		emitCompletion(w, followUpTestAnswer("discarded"))
	})
	reply, err := summaryTestComplete(ctx, m)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, reply)
}

func TestLocalProxyImageAndSummaries(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 16, 16))))
	img, err := vision.Read(&buf)
	require.NoError(t, err)

	t.Run("image", func(t *testing.T) {
		m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
			var req map[string]json.RawMessage
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			assert.Len(t, req, 4)
			assert.Contains(t, string(req["input"]), `"type":"input_image"`)
			assert.Contains(t, string(req["input"]), img.DataURL())
			emitCompletion(w, followUpTestAnswer("Image description"))
		})
		reply, err := summaryTestComplete(conversation.WithModelImage(t.Context(), img), m)
		require.NoError(t, err)
		assert.Equal(t, "Image description", reply)
	})
	for _, kind := range []string{"compaction", "memory"} {
		t.Run(kind, func(t *testing.T) {
			m := mockLocalModel(t, func(w http.ResponseWriter, r *http.Request) {
				var req map[string]json.RawMessage
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				assert.Len(t, req, 5)
				assert.JSONEq(t, `true`, string(req["stream"]))
				assert.JSONEq(t, `{"effort":"medium"}`, string(req["reasoning"]))
				assert.Contains(t, string(req["input"]), "fixture transcript")
				assert.NotEmpty(t, req["instructions"])
				emitCompletion(w, followUpTestAnswer("  Workspace facts  "))
			})
			m.tools = followUpTestTool(nil)
			m.reasoningEffort = "medium"
			var result string
			var err error
			if kind == "compaction" {
				result, err = m.Summarize(t.Context(), "fixture transcript")
			} else {
				result, err = m.SummarizeMemory(t.Context(), "week", "fixture transcript")
			}
			require.NoError(t, err)
			assert.Equal(t, "Workspace facts", result)
		})
	}
}

func TestLocalProxyFailureRetainsOriginalTextAndRequiresNestedRateLimitEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, text, code string
		limited          bool
	}{
		{name: "nested rate limit", text: "上游 HTTP 429\r\n{\"code\":-2004,\"message\":\"model QPM/TPM rate limited\"}\nfixture-key=not-a-secret  ", limited: true},
		{name: "structured nested record", text: `{"upstream":{"status":429,"code":-2004,"message":"model QPM/TPM rate limited"}}`, limited: true},
		{name: "different records cannot complete a match", text: `[{"status":429,"message":"gateway busy"},{"code":-2004,"message":"model QPM/TPM rate limited"}]`},
		{name: "separate JSON lines cannot complete a match", text: "{\"status\":429,\"message\":\"gateway busy\"}\n{\"code\":-2004,\"message\":\"model QPM/TPM rate limited\"}"},
		{name: "different lines of text cannot complete a match", text: "HTTP 429 gateway busy\n-2004: model QPM/TPM rate limited"},
		{name: "same-line HTTP and structured body", text: `HTTP 429: {"code":-2004,"message":"model TPM rate limited"}`, limited: true},
		{name: "earlier classification keeps original", code: "model_not_found", text: "未知模型\r\nfixture-key=synthetic  "},
		{name: "missing nested status", text: "业务码 -2004: model QPM/TPM rate limited"},
		{name: "missing business code", text: "HTTP 429: model QPM/TPM rate limited"},
		{name: "different upstream reason", text: "HTTP Status 429: -2004: failed to connect"},
		{name: "no upstream text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mockLocalModel(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				data, err := json.Marshal(map[string]any{"type": "response.failed", "response": map[string]any{
					"status": "failed", "error": map[string]string{"message": tc.text, "code": tc.code},
				}})
				require.NoError(t, err)
				_, err = fmt.Fprintf(w, "data: %s\n\n", data)
				assert.NoError(t, err)
			})
			reply, err := summaryTestComplete(t.Context(), m)
			if tc.code == "model_not_found" {
				require.ErrorIs(t, err, model.ErrModelNotFound)
			} else {
				require.ErrorIs(t, err, ErrLocalProxyProtocol)
			}
			assert.Empty(t, reply)
			if tc.limited {
				assert.ErrorIs(t, err, ErrLocalProxyUpstreamModelRateLimited)
			} else {
				assert.NotErrorIs(t, err, ErrLocalProxyUpstreamModelRateLimited)
			}
			original, supplied := LocalProxyFailureText(err)
			assert.Equal(t, tc.text != "", supplied)
			assert.Equal(t, tc.text, original)
			if supplied {
				assert.NotContains(t, err.Error(), tc.text)
			}
		})
	}
}
