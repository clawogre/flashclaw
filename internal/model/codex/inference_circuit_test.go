package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

func failCodexCircuitCalls(t *testing.T, circuit *model.InferenceCircuit, n int) {
	t.Helper()
	cause := errors.New("fixture preparation error")
	for range n {
		seq := circuit.Sequence()
		require.NoError(t, seq.Begin(t.Context()))
		require.ErrorIs(t, seq.Finish(t.Context(), cause), cause)
	}
}

func TestInferenceCircuitCodexCredentialRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		readErr error
		cancel  bool
	}{
		{name: "caller cancellation", readErr: context.Canceled, cancel: true},
		{name: "transport cancellation", readErr: context.Canceled},
		{name: "read timeout", readErr: context.DeadlineExceeded},
		{name: "interrupted read", readErr: io.ErrUnexpectedEOF},
		{name: "malformed JSON", readErr: io.EOF},
		{name: "malformed JSON with independent cancellation", readErr: io.EOF, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			circuit := model.NewInferenceCircuit(nil)
			failCodexCircuitCalls(t, circuit, 10)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var refreshes, posts int
			const private = "fixture-private-read-data"
			p := syntheticCodex(t, true, nil).WithInferenceCircuit(circuit)
			p.session.client.http.Transport = summaryTransport(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				assert.Equal(t, "/oauth/token", req.URL.Path)
				refreshes++
				end := traceBodyReader(func([]byte) (int, error) {
					if tc.cancel {
						cancel()
					}
					if tc.readErr == io.EOF {
						return 0, io.EOF
					}
					return 0, fmt.Errorf("%s: %w", private, tc.readErr)
				})
				body := io.MultiReader(strings.NewReader(`{"access_token":"`+private), end)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
			})
			p.inference.http.Transport = summaryTransport(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				posts++
				w := httptest.NewRecorder()
				emitCompletion(w, followUpTestAnswer("fixture answer"))
				return w.Result(), nil
			})
			_, err := summaryTestComplete(ctx, p)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), private)
			assert.Equal(t, 1, refreshes)
			assert.Zero(t, posts, "failed credential preparation must not send inference")
			if tc.cancel && tc.readErr == context.Canceled {
				require.ErrorIs(t, err, context.Canceled)
				// The caller can try again after credentials are made available.
				cred := credentials{Access: testAccess, Refresh: testRefresh, Account: testAccount, Expires: time.Now().Add(time.Hour)}
				require.NoError(t, writePrivate(filepath.Join(p.session.state, tokenFile), cred))
				got, err := summaryTestComplete(t.Context(), p)
				require.NoError(t, err)
				assert.Equal(t, "fixture answer", got)
				assert.Equal(t, 1, posts)
			} else {
				assert.NotErrorIs(t, err, context.Canceled)
				assert.ErrorContains(t, err, "invalid token response")
				_, err := summaryTestComplete(t.Context(), p)
				require.ErrorContains(t, err, "模型调用已暂停")
				assert.Zero(t, posts)
			}
			assert.Equal(t, 1, refreshes)
		})
	}
}
