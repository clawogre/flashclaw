package codex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
)

func TestInferenceRequestFailureReason(t *testing.T) {
	const private = "fixture-proxy-user:fixture-proxy-password@fixture-private.invalid"
	for _, tc := range []struct {
		name, reason string
		cause        error
	}{
		{"construct", "request_construction", nil},
		{"dns", "dns", &net.DNSError{Err: private, Name: private}},
		{"dns timeout", "timeout", &net.DNSError{Err: private, IsTimeout: true}},
		{"context deadline", "timeout", context.DeadlineExceeded},
		{"I/O deadline", "timeout", os.ErrDeadlineExceeded},
		{"canceled", "canceled", context.Canceled},
		{"eof", "eof", io.EOF},
		{"unexpected eof", "eof", io.ErrUnexpectedEOF},
		{"connection reset", "connection_closed", syscall.ECONNRESET},
		{"closed connection", "connection_closed", net.ErrClosed},
		{"unknown despite familiar text", "unknown", errors.New("lookup: connection reset by peer: EOF")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder, sink := tracedContext(t, true)
			p := syntheticCodex(t, false, nil)
			var calls int
			p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				return nil, fmt.Errorf("%s: %w", private, tc.cause)
			})
			if tc.cause == nil {
				p.inference.endpoints.responses = "https://%" + private
			}
			_, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture"}})
			require.EqualError(t, err, "send Codex inference request: Codex HTTP request failed")
			require.Equal(t, tc.reason, RequestFailureReason(fmt.Errorf("turn: %w", err)))
			var requestErr *inferenceRequestError
			require.ErrorAs(t, err, &requestErr)
			require.IsType(t, &transportError{}, errors.Unwrap(requestErr))
			diagnostic, ok := model.InferenceFailureDiagnostic(err)
			require.True(t, ok)
			assert.Equal(t, model.InferenceRequest, diagnostic.Stage)
			assert.Zero(t, diagnostic.Status)
			if tc.cause == context.Canceled {
				assert.NoError(t, ctx.Err())
				assert.Equal(t, model.InferenceReadInterrupted, diagnostic.Problem)
			}
			var urlErr *url.Error
			require.ErrorAs(t, err, &urlErr)
			if tc.cause != nil {
				assert.Equal(t, 1, calls)
				assert.ErrorIs(t, err, tc.cause)
			} else {
				assert.Zero(t, calls)
			}

			recorder.Close()
			root, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
			g := attempts[0]
			assert.Equal(t, "request", attr(g, traceMetadata+"failure_phase"))
			assert.Equal(t, tc.reason, attr(g, traceMetadata+"failure_reason"))
			assert.Empty(t, attr(g, traceMetadata+"http_status"))
			assert.Empty(t, attr(g, traceMetadata+"raw_response_gzip_base64"))
			assert.NotContains(t, g.String(), private)
			assert.NotContains(t, g.String(), "https://upstream.invalid")
			assert.NotContains(t, root.String(), private)
		})
	}
}

func TestInferenceRequestReasonScope(t *testing.T) {
	messages := []conversation.Message{{Role: "user", Content: "fixture"}}
	t.Run("OAuth refresh", func(t *testing.T) {
		ctx, recorder, sink := tracedContext(t, true)
		p := syntheticCodex(t, true, nil)
		p.session.client.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			assert.Equal(t, "/oauth/token", r.URL.Path)
			return nil, fmt.Errorf("private OAuth fixture: %w", io.EOF)
		})
		_, err := p.Complete(ctx, messages)
		require.EqualError(t, err, "refresh OAuth token: Codex HTTP request failed")
		assert.ErrorIs(t, err, io.EOF)
		assert.Empty(t, RequestFailureReason(err))
		recorder.Close()
		traceAttempts(t, sink.snapshot(), "codex.complete", 0)
	})

	t.Run("redirect response with client error", func(t *testing.T) {
		ctx, recorder, sink := tracedContext(t, true)
		p := syntheticCodex(t, false, nil)
		rejected := errors.New("private redirect fixture")
		p.inference.http.CheckRedirect = func(*http.Request, []*http.Request) error {
			return rejected
		}
		p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": {"/redirected"}},
				Body:       http.NoBody,
			}, nil
		})
		_, err := p.Complete(ctx, messages)
		require.EqualError(t, err, "send Codex inference request: Codex HTTP request failed")
		assert.ErrorIs(t, err, rejected)
		assert.Empty(t, RequestFailureReason(err))
		recorder.Close()
		_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
		assert.Empty(t, attr(attempts[0], traceMetadata+"failure_reason"))
	})

	for _, tc := range []struct {
		phase, reason string
		status        int
	}{
		{"http_status", "rate_limited", http.StatusTooManyRequests},
		{"stream", "canceled", http.StatusOK},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			ctx, recorder, sink := tracedContext(t, true)
			p := syntheticCodex(t, false, nil)
			p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				resp := &http.Response{StatusCode: tc.status}
				if tc.status == http.StatusOK {
					resp.Header = http.Header{"Content-Type": {"text/event-stream"}}
					resp.Body = io.NopCloser(iotest.ErrReader(fmt.Errorf("private SSE fixture: %w", context.Canceled)))
				} else {
					resp.Body = io.NopCloser(strings.NewReader(`{}`))
				}
				return resp, nil
			})
			_, err := p.Complete(ctx, messages)
			require.Error(t, err)
			assert.Empty(t, RequestFailureReason(err))
			if tc.status == http.StatusOK {
				assert.EqualError(t, err, "Codex HTTP request failed")
				assert.ErrorIs(t, err, context.Canceled)
			} else {
				assert.ErrorIs(t, err, ErrRateLimited)
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
			g := attempts[0]
			assert.Equal(t, tc.phase, attr(g, traceMetadata+"failure_phase"))
			assert.Equal(t, tc.reason, attr(g, traceMetadata+"failure_reason"))
			assert.Equal(t, fmt.Sprint(tc.status), attr(g, traceMetadata+"http_status"))
			assert.NotContains(t, g.String(), "private SSE fixture")
		})
	}

	t.Run("caller cancellation takes precedence", func(t *testing.T) {
		ctx, recorder, sink := tracedContext(t, true)
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		p := syntheticCodex(t, false, nil)
		p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			cancel()
			return nil, io.EOF
		})
		_, err := p.Complete(ctx, messages)
		require.Equal(t, context.Canceled, err)
		_, observed := model.InferenceFailureDiagnostic(err)
		assert.False(t, observed)
		assert.Empty(t, RequestFailureReason(err))
		recorder.Close()
		_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
		assert.Equal(t, "request", attr(attempts[0], traceMetadata+"failure_phase"))
		assert.Equal(t, "canceled", attr(attempts[0], traceMetadata+"failure_reason"))
	})
}

func TestResponsesInferenceFailureDiagnostic(t *testing.T) {
	const (
		frame = "data: {\"type\":\"response.created\"}\n\n"
		done  = "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	)
	for _, backend := range []string{"oauth", xProxyBackend, aProxyBackend, arkPlanBackend} {
		t.Run(backend, func(t *testing.T) {
			for _, tc := range []struct {
				name, body, terminal string
				readErr              error
				kind                 model.InferenceProblem
				status               int
			}{
				{name: "deadline after data", body: frame, readErr: context.DeadlineExceeded, kind: model.InferenceTimeout},
				{name: "deadline before data", readErr: context.DeadlineExceeded, kind: model.InferenceTimeout},
				{name: "connection reset", body: frame, readErr: syscall.ECONNRESET, kind: model.InferenceReadInterrupted},
				{name: "clean EOF before terminal", body: frame, kind: model.InferenceNoTerminal},
				{name: "empty stream", kind: model.InferenceEmpty},
				{name: "malformed event", body: "data: invalid\n\n", kind: model.InferenceMalformed},
				{name: "explicit failure", body: "data: {\"type\":\"response.failed\"}\n\n", kind: model.InferenceExplicitFailure, terminal: "response.failed"},
				{name: "incomplete", body: "data: {\"type\":\"response.incomplete\"}\n\n", kind: model.InferenceExplicitFailure, terminal: "response.incomplete"},
				{name: "completed with empty output", body: done, kind: model.InferenceEmpty, terminal: "response.completed"},
				{name: "HTTP rejection", status: http.StatusBadGateway},
			} {
				t.Run(tc.name, func(t *testing.T) {
					status, stage := tc.status, model.InferenceHTTP
					if status == 0 {
						status, stage = http.StatusOK, model.InferenceStream
					}
					requests := 0
					transport := summaryTransport(func(r *http.Request) (*http.Response, error) {
						defer r.Body.Close()
						requests++
						var body io.Reader = strings.NewReader(tc.body)
						if tc.readErr != nil {
							body = io.MultiReader(body, iotest.ErrReader(fmt.Errorf("private transport fixture: %w", tc.readErr)))
						}
						resp := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(body)}
						if backend != "oauth" || tc.name != "deadline after data" && tc.name != "deadline before data" {
							resp.Header.Set("Content-Type", "text/event-stream")
						}
						return resp, nil
					})
					var p *Model
					if backend == "oauth" {
						p = syntheticCodex(t, false, nil)
						p.inference.http.Transport = transport
					} else {
						endpoint := responsesEndpoint{backend: backend, baseURL: "https://fixture.invalid", http: &http.Client{Transport: transport}}
						var err error
						p, err = endpoint.NewModel("fixture", "", "")
						require.NoError(t, err)
					}
					// The OAuth regression ran through compaction. Proxies also
					// share this diagnostic with the ordinary turn path.
					var err error
					if backend == "oauth" {
						_, err = p.Summarize(t.Context(), "fixture")
					} else {
						_, err = p.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture"}})
					}
					require.Error(t, err)
					assert.Equal(t, 1, requests)
					assert.NotContains(t, err.Error(), "private transport fixture")
					d, ok := model.InferenceFailureDiagnostic(err)
					require.True(t, ok)
					assert.Equal(t, status, d.Status)
					assert.Equal(t, stage, d.Stage)
					assert.Equal(t, tc.kind, d.Problem)
					assert.Equal(t, tc.body != "", d.ReceivedBody)
					assert.Equal(t, tc.terminal, d.Terminal())
				})
			}
		})
	}
}
