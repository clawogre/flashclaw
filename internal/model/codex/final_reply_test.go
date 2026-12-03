package codex

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func TestCodexFiltersOnlyAcceptedFinalAssistantReply(t *testing.T) {
	const raw = "Here is the report.\n\n" + `<!-- flashclaw:attach {"kind":"document","path":"media/outbound/report.txt"} -->`
	const filtered = "Here is the report."
	for _, tc := range []struct {
		name, role, phase string
		refusal           bool
		deltaOnly         bool
		accepted          bool
	}{
		{name: "legacy final", role: "assistant", accepted: true},
		{name: "final phase", role: "assistant", phase: "final_answer", accepted: true},
		{name: "commentary phase", role: "assistant", phase: "commentary"},
		{name: "tool output", role: "tool", phase: "final_answer"},
		{name: "refusal event", role: "assistant", phase: "final_answer", refusal: true},
		{name: "delta without final item", role: "assistant", deltaOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := finalReplyTestModel(t, summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.refusal {
					summaryTestEvents(w, `{"type":"response.refusal.done","refusal":"Refused"}`)
				}
				if tc.deltaOnly {
					summaryTestEvents(w, fmt.Sprintf(`{"type":"response.output_text.delta","delta":%q}`, raw))
					emitCompletion(w)
				} else {
					item := followUpTestAnswer(raw)
					item["role"], item["phase"] = tc.role, tc.phase
					emitCompletion(w, item)
				}
				return w.Result(), nil
			}))
			calls := 0
			ctx := conversation.WithFinalReplyFilter(t.Context(), func(text string) string {
				calls++
				if text != raw {
					t.Errorf("filter got %q, want final assistant text", text)
				}
				return filtered
			})
			want, wantCalls := raw, 0
			if tc.accepted {
				want, wantCalls = filtered, 1
			}
			got, err := summaryTestComplete(ctx, m)
			if err != nil || got != want || calls != wantCalls {
				t.Fatalf("completion = %q, %v, filter called %d times, want %q and %d", got, err, calls, want, wantCalls)
			}
		})
	}
}

func finalReplyTestModel(t *testing.T, transport http.RoundTripper) *Model {
	t.Helper()
	state := t.TempDir()
	if err := os.Chmod(state, 0700); err != nil {
		t.Fatal(err)
	}
	session, err := NewSession(state)
	require.NoError(t, err)
	creds := credentials{Access: mockAccess("fixture"), Refresh: "fixture", Account: "fixture", Expires: time.Now().Add(time.Hour)}
	if err := writePrivate(filepath.Join(state, tokenFile), creds); err != nil {
		t.Fatal(err)
	}
	session.client.endpoints = endpoints{responses: "https://model.invalid/responses"}
	session.client.http.Transport = transport
	m, err := NewModel(session, "test-model", "System prompt", "")
	require.NoError(t, err)
	return m
}
