package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
)

func TestInferenceCircuitAcrossCodexEndpoints(t *testing.T) {
	ctx := t.Context()
	circuit := model.NewInferenceCircuit(nil)
	input := []conversation.Message{{Role: "user", Content: "fixture"}}
	session, err := NewSession(filepath.Join(t.TempDir(), "codex"))
	require.NoError(t, err)
	missing, err := NewModel(session, "fixture", "", "")
	require.NoError(t, err)
	missing.WithInferenceCircuit(circuit)
	for range 7 {
		_, err := missing.Complete(ctx, input)
		require.ErrorIs(t, err, ErrLoginRequired)
	}

	var proxyCalls int
	var proxies []*Model
	for _, backend := range []string{xProxyBackend, aProxyBackend, arkPlanBackend} {
		endpoint := responsesEndpoint{backend: backend, baseURL: "https://fixture.invalid", http: &http.Client{
			Transport: summaryTransport(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				proxyCalls++
				return nil, io.ErrUnexpectedEOF
			}),
		}}
		p, err := endpoint.NewModel("fixture", "", "")
		require.NoError(t, err)
		p.WithInferenceCircuit(circuit)
		proxies = append(proxies, p)
		_, err = p.Complete(ctx, input)
		d, ok := model.InferenceFailureDiagnostic(err)
		require.True(t, ok)
		assert.Equal(t, model.InferenceReadInterrupted, d.Problem)
	}

	var oauthCalls int
	p := syntheticCodex(t, false, nil).WithInferenceCircuit(circuit)
	p.inference.http.Transport = summaryTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		oauthCalls++
		body := io.MultiReader(strings.NewReader("data: {\"type\":\"response.created\"}\n\n"), iotest.ErrReader(context.DeadlineExceeded))
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
	})
	_, err = p.Summarize(ctx, "fixture transcript")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	d, ok := model.InferenceFailureDiagnostic(err)
	require.True(t, ok)
	assert.Equal(t, model.InferenceTimeout, d.Problem)
	assert.Equal(t, http.StatusOK, d.Status)
	assert.True(t, d.ReceivedBody)
	assert.Empty(t, d.Terminal())

	_, err = missing.Complete(ctx, input)
	_, paused := errors.AsType[*model.InferencePausedError](err)
	require.True(t, paused, "refusal precedes credential acquisition")
	for _, p := range append(proxies, p) {
		_, err := p.SummarizeDailyMemory(ctx, "fixture day", nil)
		require.ErrorContains(t, err, "5 分钟内累计失败 11 次")
	}
	assert.Equal(t, 3, proxyCalls)
	assert.Equal(t, 1, oauthCalls)
}
