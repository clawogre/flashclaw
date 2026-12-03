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

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/redact"
)

func TestCodexRequestTimeouts(t *testing.T) {
	s, err := NewSession(t.TempDir())
	require.NoError(t, err)
	m, err := NewModel(s, "test-model", "", "")
	require.NoError(t, err)
	if got, want := s.client.http.Timeout, 75*time.Second; got != want {
		t.Errorf("OAuth request timeout = %v, want %v", got, want)
	}
	if got, want := m.inference.http.Timeout, 10*time.Minute; got != want {
		t.Errorf("inference request timeout = %v, want %v", got, want)
	}
}

func TestCompleteReplaysTextHistoryWithoutTools(t *testing.T) {
	const prompt = "Workspace test instructions.\n\n- Keep formatting."
	access := mockAccess("workspace")
	s := testSession(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer "+access || r.Header.Get("ChatGPT-Account-Id") != "workspace" || r.Header.Get("originator") != "flashclaw" || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("wrong inference request")
		}
		var req struct {
			Model              string
			Store              *bool
			Stream             bool
			Input              []inputItem
			Instructions       string
			Tools              json.RawMessage
			PreviousResponseID string `json:"previous_response_id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "test-model" || req.Store == nil || *req.Store || !req.Stream || req.Instructions != prompt || req.Tools != nil || req.PreviousResponseID != "" || len(req.Input) != 3 {
			t.Error("wrong request body")
			w.WriteHeader(400)
			return
		}
		roles := []string{"user", "assistant", "user"}
		text := []string{"first", "prior", "follow-up"}
		for i, item := range req.Input {
			if item.Type != "message" || item.Role != roles[i] || len(item.Content) != 1 || item.Content[0]["text"] != text[i] {
				t.Errorf("wrong history item %d: %#v", i, item)
				continue
			}
			if i == 1 {
				a, ok := item.Content[0]["annotations"].([]any)
				if item.Status != "completed" || item.Content[0]["type"] != "output_text" || !ok || len(a) != 0 {
					t.Error("wrong assistant replay shape")
				}
			} else if item.Content[0]["type"] != "input_text" || item.Status != "" {
				t.Error("wrong user replay shape")
			}
		}
		w.Header().Set("Content-Type", "text/plain")
		if _, err := fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
		if _, err := fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"final text\"}]}]}}\n\n"); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	if err := os.MkdirAll(s.state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writePrivate(filepath.Join(s.state, tokenFile), credentials{Access: access, Refresh: "refresh", Account: "workspace", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	m, err := NewModel(s, "test-model", prompt, "")
	require.NoError(t, err)
	got, err := m.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "first"}, {Role: "assistant", Content: "prior"}, {Role: "user", Content: "follow-up"}})
	if err != nil || got != "final text" {
		t.Fatalf("got %q, %v", got, err)
	}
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
			if v.text != "" || !errors.Is(err, tt.want) || strings.Contains(err.Error(), "private error") != (tt.status != http.StatusOK && strings.Contains(tt.body, "private error")) {
				t.Fatalf("got %q, %v", v.text, err)
			}
		})
	}
}

func TestProtocolReasonForStreamFailures(t *testing.T) {
	const secret = "private response payload"
	frame := func(data string) string { return "data: " + data + "\n\n" }
	for _, tc := range []struct {
		name, typ, body, reason string
	}{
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
			if result.text != "" || !errors.Is(err, ErrProtocol) || ProtocolReason(fmt.Errorf("wrapped: %w", err)) != tc.reason || strings.Contains(err.Error(), secret) != (tc.name == "error") {
				t.Fatalf("result text = %q, error = %v, reason = %q, want %q", result.text, err, ProtocolReason(err), tc.reason)
			}
		})
	}
	_, err := readCompletion(iotest.ErrReader(errors.New(secret)), responseOptions{})
	if !errors.Is(err, ErrProtocol) || ProtocolReason(err) != "sse_read_failed" || strings.Contains(err.Error(), secret) {
		t.Fatalf("read fault = %v (%q)", err, ProtocolReason(err))
	}
	_, err = readCompletion(iotest.ErrReader(context.DeadlineExceeded), responseOptions{})
	if !errors.Is(err, context.DeadlineExceeded) || ProtocolReason(err) != "" {
		t.Fatalf("read deadline = %v (%q)", err, ProtocolReason(err))
	}
	for _, err := range []error{nil, ErrQuota, ErrRateLimited, ErrLoginRequired, errors.New(secret)} {
		if reason := ProtocolReason(err); reason != "" {
			t.Errorf("unrelated error %v got reason %q", err, reason)
		}
	}
	if got := ProtocolReason(ErrProtocol); got != "unspecified" {
		t.Errorf("bare sentinel reason = %q", got)
	}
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
			provider := syntheticCodex(t, false, func(w http.ResponseWriter, _ *http.Request) {
				if _, err := fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"prior stream text\"}\n\n"); err != nil {
					t.Errorf("write fixture response: %v", err)
				}
				sse(w, map[string]any{"type": "response.reasoning_text.done", "text": "prior reasoning fixture"})
				message := "Human diagnostic 🧪 " + strings.Join([]string{configured, testAccess, testRefresh, testAccount, "sk-fixture-pattern", "https://upstream.invalid/responses"}, " ")
				diagnostic := map[string]any{"code": code, "message": message, "body": rawMarker}
				switch tc.name {
				case "error":
					sse(w, map[string]any{"type": "error", "code": code, "message": message, "body": rawMarker, "encrypted_content": "opaque reasoning fixture"})
				default:
					sse(w, map[string]any{"type": "response.failed", "response": map[string]any{"error": diagnostic, "raw": rawMarker, "encrypted_content": "opaque reasoning fixture"}})
				}
			})
			ctx := redact.WithSecrets(t.Context(), configured)
			text, err := provider.Complete(ctx, []conversation.Message{{Role: "user", Content: "synthetic input"}})
			prefix := tc.cause.Error() + ": "
			diagnostic, ok := strings.CutPrefix(err.Error(), prefix)
			if text != "" || !errors.Is(err, tc.cause) || ProtocolReason(err) != string(tc.reason) || !ok ||
				!json.Valid([]byte(diagnostic)) || !strings.Contains(diagnostic, rawMarker) || !strings.Contains(diagnostic, code) ||
				!strings.Contains(diagnostic, "Human diagnostic 🧪 [REDACTED] [REDACTED] [REDACTED] [REDACTED] [REDACTED] [REDACTED]") ||
				strings.Contains(diagnostic, "prior stream text") || strings.Contains(diagnostic, "prior reasoning fixture") ||
				strings.Contains(diagnostic, "opaque reasoning fixture") {
				t.Fatalf("text=%q error=%v protocol=%q", text, err, ProtocolReason(err))
			}
		})
	}
}

func TestCodexTransportErrorKeepsCause(t *testing.T) {
	cause := errors.New("internal transport diagnostic with opaque credential")
	c := client{http: &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		return nil, cause
	})}}
	_, err := c.post(t.Context(), "https://synthetic.invalid?token=opaque", "application/json", strings.NewReader("{}"), nil)
	if !errors.Is(err, cause) || err.Error() != "Codex HTTP request failed" {
		t.Fatalf("wrong transport error: %v", err)
	}
}
