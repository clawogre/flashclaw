package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
)

func TestCodexRequestTimeouts(t *testing.T) {
	s, err := NewSession(t.TempDir())
	require.NoError(t, err)
	m, err := NewModel(s, "test-model", "", "")
	require.NoError(t, err)
	assert.Equal(t, 75*time.Second, s.client.http.Timeout, "OAuth request timeout")
	assert.Equal(t, model.InferenceRequestTimeout, m.inference.http.Timeout, "inference request timeout")

	started := time.Now()
	requestCtx, stop := localInferenceRequestContext(t.Context())
	defer stop()
	deadline, ok := requestCtx.Deadline()
	require.True(t, ok, "local inference must have a deadline")
	assert.WithinDuration(t, started.Add(model.InferenceRequestTimeout), deadline, time.Second)
}

func TestCompleteReplaysTextHistoryWithoutTools(t *testing.T) {
	const prompt = "Workspace test instructions.\n\n- Keep formatting."
	access := mockAccess("workspace")
	s := testSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/responses", r.URL.Path, "inference endpoint")
		assert.Equal(t, "Bearer "+access, r.Header.Get("Authorization"), "Authorization header")
		assert.Equal(t, "workspace", r.Header.Get("ChatGPT-Account-Id"), "account header")
		assert.Equal(t, "flashclaw", r.Header.Get("originator"), "originator header")
		assert.Equal(t, "text/event-stream", r.Header.Get("Accept"), "Accept header")
		var req struct {
			Model              string
			Store              *bool
			Stream             bool
			Input              []inputItem
			Instructions       string
			Tools              json.RawMessage
			PreviousResponseID string `json:"previous_response_id"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode inference request") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !assert.Equal(t, "test-model", req.Model, "inference model") ||
			!assert.NotNil(t, req.Store, "store must be set explicitly") ||
			!assert.False(t, *req.Store, "store must be disabled") ||
			!assert.True(t, req.Stream, "streaming must be enabled") ||
			!assert.Equal(t, prompt, req.Instructions) ||
			!assert.Nil(t, req.Tools, "text-only request must omit tools") ||
			!assert.Empty(t, req.PreviousResponseID, "history replay must not reference a previous response") ||
			!assert.Len(t, req.Input, 3, "history replay messages") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		roles := []string{"user", "assistant", "user"}
		text := []string{"first", "prior", "follow-up"}
		for i, item := range req.Input {
			assert.Equal(t, "message", item.Type, "history item %d type", i)
			assert.Equal(t, roles[i], item.Role, "history item %d role", i)
			if !assert.Len(t, item.Content, 1, "history item %d content", i) {
				continue
			}
			part := item.Content[0]
			assert.Equal(t, text[i], part["text"], "history item %d text", i)
			if i == 1 {
				assert.Equal(t, "completed", item.Status, "assistant replay status")
				assert.Equal(t, "output_text", part["type"], "assistant replay part type")
				annotations, ok := part["annotations"].([]any)
				if assert.True(t, ok, "assistant annotations must be an array") {
					assert.Len(t, annotations, 0, "assistant replay annotations")
				}
			} else {
				assert.Equal(t, "input_text", part["type"], "user replay part type")
				assert.Empty(t, item.Status, "user replay status")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		summaryTestEvents(w, `{"type":"response.output_text.delta","delta":"partial"}`,
			strings.Replace(summaryTestFinal, "response.completed", "response.done", 1),
			`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"final text"}]}]}}`)
	}))
	require.NoError(t, os.MkdirAll(s.state, 0700))
	require.NoError(t, writePrivate(filepath.Join(s.state, tokenFile), credentials{Access: access, Refresh: "refresh", Account: "workspace", Expires: time.Now().Add(time.Hour)}))
	m, err := NewModel(s, "test-model", prompt, "")
	require.NoError(t, err)
	got, err := m.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "first"}, {Role: "assistant", Content: "prior"}, {Role: "user", Content: "follow-up"}})
	require.NoError(t, err)
	require.Equal(t, "final text", got)
}

func TestFailureNeverReturnsPartialText(t *testing.T) {
	delta := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
	for _, tt := range []struct {
		name, typ, body string
		status          int
		want            error
	}{
		{"partial EOF", "text/event-stream", delta, 200, ErrProtocol},
		{"sentinel only", "text/event-stream", delta + "data: [DONE]\n\n", 200, ErrProtocol},
		{"partial quota", "text/event-stream", delta + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\"}}}\n\n", 200, ErrQuota},
		{"HTML success", "text/html", "<body>private error</body>", 200, ErrProtocol},
		{"unauthorized", "application/json", `{"error":{"message":"private error"}}`, 401, ErrLoginRequired},
		{"quota", "application/json", `{"error":{"type":"usage_not_included","message":"private error"}}`, 429, ErrQuota},
		{"rate", "application/json", `{"error":{"code":"rate_limit_exceeded"}}`, 429, ErrRateLimited},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := readResponse(&http.Response{StatusCode: tt.status, Header: http.Header{"Content-Type": {tt.typ}}, Body: io.NopCloser(strings.NewReader(tt.body))}, responseOptions{})
			assert.Empty(t, v.text, "failure returned partial completion text")
			require.ErrorIs(t, err, tt.want)
			if tt.status != http.StatusOK && strings.Contains(tt.body, "private error") {
				assert.Contains(t, err.Error(), "private error", "HTTP diagnostic must retain the response body")
			} else {
				assert.NotContains(t, err.Error(), "private error")
			}
		})
	}
}

func TestProtocolReasonForStreamFailures(t *testing.T) {
	const secret = "private response payload"
	frame := func(data string) string { return "data: " + data + "\n\n" }
	alias := frame(strings.Replace(summaryTestFinal, "response.completed", "response.done", 1))
	for _, tc := range []struct {
		name, typ, body, reason string
	}{
		{"alias before EOF", "text/event-stream", alias, "sse_unexpected_eof"},
		{"alias before failure", "text/event-stream", alias + frame(fmt.Sprintf(`{"type":"response.failed","response":{"error":{"message":%q}}}`, secret)), "sse_response_failed"},
		{"not SSE", "text/plain", secret, "sse_expected_stream"},
		{"not JSON", "text/event-stream", frame(secret), "sse_invalid_event"},
		{"no event type", "text/event-stream", frame("{}"), "sse_invalid_event"},
		{"oversized line", "text/event-stream", frame(strings.Repeat("x", 512<<10)), "sse_event_size_limit"},
		{"oversized frame", "text/event-stream", "data: " + strings.Repeat("x", 300<<10) + "\ndata: " + strings.Repeat("x", 300<<10) + "\n\n", "sse_event_size_limit"},
		{"oversized delta", "text/event-stream", frame(fmt.Sprintf("{\"type\":\"response.output_text.delta\",\"delta\":%q}", strings.Repeat("x", (128<<10)+1))), "sse_text_size_limit"},
		{"stream limit", "text/event-stream", strings.Repeat(":a\n\n", (8<<20)/4+1), "sse_stream_size_limit"},
		{"wrong terminal status", "text/event-stream", frame("{\"type\":\"response.completed\",\"response\":{\"status\":\"in_progress\"}}"), "sse_terminal_not_completed"},
		{"wrong message content", "text/event-stream", frame("{\"type\":\"response.completed\",\"response\":{\"output\":[{\"type\":\"message\",\"content\":{}}]}}"), "sse_invalid_message_content"},
		{"empty completion", "text/event-stream", frame("{\"type\":\"response.completed\"}"), "sse_empty_completion"},
		{"failed", "text/event-stream", frame("{\"type\":\"response.failed\"}"), "sse_response_failed"},
		{"incomplete", "text/event-stream", frame("{\"type\":\"response.incomplete\"}"), "sse_response_incomplete"},
		{"cancelled", "text/event-stream", frame("{\"type\":\"response.cancelled\"}"), "sse_response_cancelled"},
		{"error", "text/event-stream", frame(fmt.Sprintf("{\"type\":\"error\",\"code\":%q}", secret)), "sse_error_event"},
		{"EOF before completion", "text/event-stream", frame("[DONE]"), "sse_unexpected_eof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := readResponse(&http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.typ}}, Body: io.NopCloser(strings.NewReader(tc.body))}, responseOptions{})
			assert.Empty(t, result.text, "protocol failure returned completion text")
			require.ErrorIs(t, err, ErrProtocol)
			assert.Equal(t, tc.reason, ProtocolReason(fmt.Errorf("wrapped: %w", err)), "wrapped protocol reason")
			if tc.name == "error" || tc.name == "alias before failure" {
				assert.Contains(t, err.Error(), secret, "upstream error event code")
			} else {
				assert.NotContains(t, err.Error(), secret)
			}
		})
	}
	_, err := readCompletion(iotest.ErrReader(errors.New(secret)), responseOptions{})
	require.ErrorIs(t, err, ErrProtocol)
	require.Equal(t, "sse_read_failed", ProtocolReason(err))
	require.NotContains(t, err.Error(), secret)
	_, err = readCompletion(iotest.ErrReader(context.DeadlineExceeded), responseOptions{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, ProtocolReason(err), "read deadline is not a protocol failure")
	for _, err := range []error{nil, ErrQuota, ErrRateLimited, ErrLoginRequired, errors.New(secret)} {
		assert.Empty(t, ProtocolReason(err), "unrelated error: %v", err)
	}
	assert.Equal(t, "unspecified", ProtocolReason(ErrProtocol), "bare protocol sentinel")
}

func TestCodexStreamFailureStructuredDiagnostic(t *testing.T) {
	const configured = "configured-fixture-key!"
	const rawMarker = "synthetic raw body marker"
	for _, tc := range []struct {
		name   string
		reason protocolReason
		cause  error
	}{
		{"response.failed", sseResponseFailed, sseResponseFailed},
		{"error", sseErrorEvent, sseErrorEvent},
		{"classified quota", "", ErrQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := "unknown_synthetic_code"
			if tc.cause == ErrQuota {
				code = "usage_limit_reached"
			}
			message := "Human diagnostic 🧪 " + strings.Join([]string{configured, testAccess, testRefresh, testAccount, "sk-fixture-pattern", "https://upstream.invalid/responses"}, " ") + "\r\n第二行  \t\n "
			provider := syntheticCodex(t, false, func(w http.ResponseWriter, _ *http.Request) {
				if _, err := fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"prior stream text\"}\n\n"); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
				sse(w, map[string]any{"type": "response.reasoning_text.done", "text": "prior reasoning fixture"})
				diagnostic := map[string]any{"code": code, "message": message, "body": rawMarker}
				switch tc.name {
				case "error":
					sse(w, map[string]any{"type": "error", "code": code, "message": message, "body": rawMarker, "encrypted_content": "opaque reasoning fixture"})
				default:
					sse(w, map[string]any{"type": "response.failed", "response": map[string]any{"error": diagnostic, "raw": rawMarker, "encrypted_content": "opaque reasoning fixture"}})
				}
			})
			text, err := provider.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "synthetic input"}})
			prefix := tc.cause.Error() + ": "
			assert.Empty(t, text, "failure returned streamed text")
			require.ErrorIs(t, err, tc.cause)
			assert.Equal(t, string(tc.reason), ProtocolReason(err))
			diagnostic, ok := strings.CutPrefix(err.Error(), prefix)
			require.True(t, ok, "missing diagnostic prefix %q", prefix)
			assert.True(t, json.Valid([]byte(diagnostic)), "diagnostic must be valid JSON")
			assert.Contains(t, diagnostic, rawMarker)
			assert.Contains(t, diagnostic, code)
			encoded, encodeErr := json.Marshal(message)
			require.NoError(t, encodeErr)
			assert.Contains(t, diagnostic, string(encoded))
			original, state := model.ProviderOriginal(err)
			assert.Equal(t, model.ProviderOriginalComplete, state)
			assert.Equal(t, message, original)
			assert.NotContains(t, original, "encrypted_content")
			assert.NotContains(t, original, rawMarker)
			assert.Contains(t, diagnostic, `"encrypted_content":"opaque reasoning fixture"`)
			for _, omitted := range []string{"prior stream text", "prior reasoning fixture"} {
				assert.NotContains(t, diagnostic, omitted)
			}
		})
	}
}

func TestCodexTransportErrorKeepsCause(t *testing.T) {
	var cause error
	c := client{http: &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		cause = fmt.Errorf("transport fixture %s %s: %w", r.URL, r.Header.Get("Authorization"), context.DeadlineExceeded)
		return nil, cause
	})}}
	_, err := c.post(t.Context(), "https://synthetic.invalid?token=opaque", "application/json", strings.NewReader("{}"),
		map[string]string{"Authorization": "Bearer " + testAccess})
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualError(t, err, "Codex HTTP request failed")
}
