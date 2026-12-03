package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestInferenceHTTPDiagnosticsWithoutTracing(t *testing.T) {
	const echoed = "synthetic chat and workspace memory"
	const plain = echoed + " sk-fixture-diagnostic"
	const body = `{ "error": {"code":"unknown_fixture","message":"` + echoed + `"}, "unknown":[123,{"api_key":"opaque-field-value"}], "credential":"%s" }`
	const redactedBody = `{ "error": {"code":"unknown_fixture","message":"` + echoed + `"}, "unknown":[123,{"api_key":"[REDACTED]"}], "credential":"[REDACTED]" }`
	for _, backend := range []string{"openai", "codex"} {
		for _, tc := range []struct {
			name, body, want string
			readErr          error
		}{
			{name: "JSON retains layout and unknown fields", body: body, want: redactedBody},
			{name: "plain text", body: plain, want: echoed + " [REDACTED]"},
			{name: "oversized", body: strings.Repeat("x", (1<<20)+1) + "partial-fixture", want: "provider diagnostic omitted (size limit)"},
			{name: "partial read", body: "partial-fixture", readErr: io.ErrUnexpectedEOF, want: "provider diagnostic omitted (incomplete read)"},
			{name: "binary", body: "binary-fixture\x00\xff", want: "provider diagnostic omitted (invalid UTF-8 or binary data)"},
		} {
			t.Run(backend+"/"+tc.name, func(t *testing.T) {
				wire := tc.body
				if wire == body {
					secret := testAPIKey
					if backend == "codex" {
						secret = testAccess
					}
					wire = fmt.Sprintf(body, secret)
				}
				transport := summaryTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					var reader io.Reader = strings.NewReader(wire)
					if tc.readErr != nil {
						reader = io.MultiReader(reader, iotest.ErrReader(tc.readErr))
					}
					return &http.Response{StatusCode: 429, Body: io.NopCloser(reader)}, nil
				})
				var p conversation.Model
				prefix := "model HTTP status 429"
				if backend == "openai" {
					p = traceOpenAI(t, transport)
				} else {
					codex := syntheticCodex(t, false, func(http.ResponseWriter, *http.Request) {
						t.Error("unexpected auth request")
					})
					codex.inference.http.Transport = transport
					p = codex
					prefix = ErrRateLimited.Error() + " (HTTP 429)"
				}
				_, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: echoed}})
				if err == nil || err.Error() != prefix+": "+tc.want || (backend == "codex" && !errors.Is(err, ErrRateLimited)) {
					t.Fatalf("wrong diagnostic: %v", err)
				}
			})
		}
	}
}

func TestCodexDiagnosticsScrubRotatedCredentials(t *testing.T) {
	access := mockAccess(testAccount)
	const refresh = "new-opaque-refresh-fixture"
	const retained = "echoed synthetic workspace note"
	var refreshes int
	p := syntheticCodex(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			refreshes++
			if _, err := fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, access, refresh); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"unknown": []string{
			retained, testAccess, testRefresh, access, refresh, testAccount,
		}}), "write diagnostic response")
	})
	const expected = "Codex inference HTTP 503: {\"unknown\":[\"echoed synthetic workspace note\",\"[REDACTED]\",\"[REDACTED]\",\"[REDACTED]\",\"[REDACTED]\",\"[REDACTED]\"]}\n"
	for range 2 {
		_, err := p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
		if err == nil || err.Error() != expected {
			t.Fatalf("unexpected rotated credential diagnostic: %v", err)
		}
	}
	require.Equal(t, 1, refreshes, "refresh requests = %d", refreshes)
}

func TestCodexFailureEventOmitsIncompleteOrAmbiguousFrame(t *testing.T) {
	const frame = `data: {"type":"error","code":"usage_limit_reached","message":"fixture marker"}`
	_, err := readCompletion(strings.NewReader(frame+"\n"), responseOptions{})
	if !errors.Is(err, sseUnexpectedEOF) || strings.Contains(err.Error(), "fixture marker") {
		t.Fatalf("incomplete event error: %v", err)
	}
	ambiguous := strings.Replace(frame, `"message":`, `"message":"extra","message":`, 1)
	_, err = readCompletion(strings.NewReader(ambiguous+"\n\n"), responseOptions{})
	if !errors.Is(err, ErrQuota) || !strings.Contains(err.Error(), "ambiguous event JSON") || strings.Contains(err.Error(), "fixture marker") {
		t.Fatalf("ambiguous event error: %v", err)
	}
}
