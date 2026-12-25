package progresstest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model/codex"
	"github.com/stretchr/testify/require"
)

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ArkTextOnly runs the production adapter against an in-memory response,
// leaving the caller's real channel progress sink installed. Non-parallel test.
func ArkTextOnly(t *testing.T, ctx context.Context, line, tail string) {
	t.Helper()
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = fixtureTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		require.Equal(t, "https://ark.cn-beijing.volces.com/api/plan/v3/responses", r.URL.String())
		const delta = "data: {\"type\":\"response.reasoning_text.delta\",\"delta\":%q}\n\n"
		wire := fmt.Sprintf(delta, "\r\n　") + fmt.Sprintf(delta, line) + fmt.Sprintf(delta, tail+"\n未展示的后文") + `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"r","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}` + "\n\n"
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire)), Request: r}, nil
	})
	m, err := codex.NewArkPlanModel("fixture", "", "max", "fixture-key")
	require.NoError(t, err)
	reply, err := m.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture input"}})
	require.NoError(t, err)
	require.Equal(t, "ok", reply)
}
