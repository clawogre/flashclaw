package tracing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestExportHTTPTransportResetsAttemptStatus(t *testing.T) {
	calls := 0
	transport := exportHTTPTransport{transport: exportTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		calls++
		if calls == 2 {
			return nil, context.DeadlineExceeded
		}
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusServiceUnavailable)
		return w.Result(), nil
	})}
	var status int
	ctx := context.WithValue(t.Context(), exportAttemptKey{}, &status)
	client := &http.Client{Transport: transport}
	makeRequest := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://trace-exporter.invalid", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		return client.Do(req)
	}
	resp, err := makeRequest()
	require.NoError(t, err)
	_ = resp.Body.Close()
	if status != http.StatusServiceUnavailable {
		t.Fatalf("observed status = %d, want 503", status)
	}
	if _, err := makeRequest(); !errors.Is(err, context.DeadlineExceeded) || status != 0 {
		t.Fatalf("second attempt = status %d, error %v; want a deadline without a stale status", status, err)
	}
}

type legacyExportTransport struct {
	started chan *http.Request
	stopped chan *http.Request
	closed  atomic.Bool
}

func (t *legacyExportTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	t.started <- req
	select {
	case canceled := <-t.stopped:
		if canceled != req {
			return nil, errors.New("canceled a different request")
		}
		return nil, context.Canceled
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

func (t *legacyExportTransport) CancelRequest(req *http.Request) { t.stopped <- req }

func (t *legacyExportTransport) CloseIdleConnections() { t.closed.Store(true) }

func TestExportHTTPTransportForwardsLifecycle(t *testing.T) {
	base := &legacyExportTransport{started: make(chan *http.Request, 1), stopped: make(chan *http.Request, 1)}
	client := &http.Client{Transport: exportHTTPTransport{transport: base}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://trace-exporter.invalid", http.NoBody)
	require.NoError(t, err)
	legacyCancel := make(chan struct{})
	req.Cancel = legacyCancel //nolint:staticcheck // Exercise cancellation by clients that still use Request.Cancel.
	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(req)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-base.started:
		close(legacyCancel)
	case <-ctx.Done():
		t.Fatal("request did not reach the transport")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("legacy cancellation returned %v, want context.Canceled", err)
	}
	client.CloseIdleConnections()
	if !base.closed.Load() {
		t.Fatal("idle connection close did not reach the transport")
	}
}
