package tracing

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
)

type exportTransport func(*http.Request) (*http.Response, error)

func (f exportTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testRecorder(t *testing.T, logger *zap.Logger, transport exportTransport) *Recorder {
	t.Helper()
	recorder, err := New(config.Tracing{
		CaptureContent: true, PublicKey: "synthetic-public", SecretKey: "synthetic-secret",
		Endpoint: "https://trace-exporter.invalid" + tracesPath,
	}, "", logger, &http.Client{Transport: transport})
	require.NoError(t, err)
	t.Cleanup(recorder.Close)
	return recorder
}

func TestExportQueueDoesNotBlockTurn(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	recorder := testRecorder(t, zap.New(core), func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-unblock:
			return httptest.NewRecorder().Result(), nil
		}
	})
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	ctx := recorder.Context(t.Context())
	_, root := StartTurn(ctx, "test", "")
	root.End(nil)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("export did not start")
	}
	submitted := make(chan struct{})
	go func() {
		for range exportQueueSize + 5 {
			_, root := StartTurn(ctx, "queued", "")
			root.End(nil)
		}
		close(submitted)
	}()
	select {
	case <-submitted:
	case <-time.After(time.Second):
		t.Fatal("span completion blocked on exporter")
	}
	if got := recorder.queue.dropped.Load(); got != 5 {
		t.Fatalf("dropped spans = %d, want 5", got)
	}
	release()
	recorder.Close()
	entries := logs.FilterMessage("Model trace data loss").All()
	if len(entries) != 1 || entries[0].ContextMap()["dropped_spans"] != uint64(5) {
		t.Fatal("queue overflow was not reported")
	}
}

func TestExportFailureReportsSafeDiagnostic(t *testing.T) {
	const privateText = "synthetic response body with private details"
	for _, tc := range []struct {
		name, reason string
		status       int
		transportErr error
	}{
		{name: "deadline", reason: "timeout", transportErr: fmt.Errorf("%s: %w", privateText, context.DeadlineExceeded)},
		{name: "network timeout", reason: "timeout", transportErr: &net.DNSError{Err: privateText, IsTimeout: true}},
		{name: "wrapped network timeout", reason: "timeout", transportErr: fmt.Errorf("dial: %w", &net.DNSError{Err: privateText, IsTimeout: true})},
		{name: "network failure", reason: "network_error", transportErr: errors.New(privateText)},
		{name: "canceled", reason: "canceled", transportErr: context.Canceled},
		{name: "unauthorized", reason: "http_error", status: http.StatusUnauthorized},
		{name: "unavailable", reason: "http_error", status: http.StatusServiceUnavailable},
		{name: "OTLP partial success", reason: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			calls := 0
			recorder := testRecorder(t, zap.New(core), func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				calls++
				assert.NotEqual(t, "", req.Header.Get("Authorization"), "expected authenticated export request")
				if tc.transportErr != nil {
					return nil, tc.transportErr
				}
				w := httptest.NewRecorder()
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, privateText)
				} else {
					w.Header().Set("Content-Type", "application/x-protobuf")
					packet, err := proto.Marshal(&collector.ExportTraceServiceResponse{
						PartialSuccess: &collector.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: privateText},
					})
					if err != nil {
						return nil, err
					}
					_, _ = w.Write(packet)
				}
				return w.Result(), nil
			})
			_, root := StartTurn(recorder.Context(t.Context()), "request", "")
			root.End(nil)
			recorder.Close()
			if calls != 1 || recorder.queue.failed.Load() != 1 {
				t.Fatalf("export requests = %d, failed span count = %d, want 1 and 1", calls, recorder.queue.failed.Load())
			}
			entries := logs.All()
			if len(entries) != 1 || entries[0].Message != "Model trace data loss" {
				t.Fatal("missing single loss warning")
			}
			want := map[string]any{"dropped_spans": uint64(0), "spans_in_failed_exports": uint64(1),
				"incomplete_payloads": uint64(0), "last_export_failure": tc.reason}
			if tc.status != 0 {
				want["last_export_http_status"] = int64(tc.status)
			}
			// Match the full set to exclude the endpoint, authorization, and response body.
			if got := entries[0].ContextMap(); !reflect.DeepEqual(got, want) {
				t.Fatalf("fields = %v, want %v", got, want)
			}
		})
	}
}

func TestExportFailureLatestDiagnosticAndRateLimit(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	calls := 0
	recorder := testRecorder(t, zap.New(core), func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		calls++
		w := httptest.NewRecorder()
		switch calls {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 3:
			return nil, context.DeadlineExceeded
		}
		return w.Result(), nil
	})
	ctx, cancel := context.WithTimeout(recorder.Context(t.Context()), 3*time.Second)
	defer cancel()
	for i := 1; i <= 4; i++ {
		_, root := StartTurn(ctx, "request", "")
		root.End(nil)
		require.NoError(t, recorder.queue.ForceFlush(ctx))
		if calls != i || logs.Len() != 1 {
			t.Fatalf("after flush %d, got %d requests and %d warnings; want %d and 1", i, calls, logs.Len(), i)
		}
	}
	recorder.Close()
	entries := logs.FilterMessage("Model trace data loss").All()
	if len(entries) != 2 {
		t.Fatalf("warnings after shutdown = %d, want 2", len(entries))
	}
	first, last := entries[0].ContextMap(), entries[1].ContextMap()
	if first["spans_in_failed_exports"] != uint64(1) || first["last_export_failure"] != "http_error" ||
		first["last_export_http_status"] != int64(http.StatusUnauthorized) {
		t.Fatalf("initial warning fields = %v", first)
	}
	if last["spans_in_failed_exports"] != uint64(3) || last["last_export_failure"] != "timeout" || last["last_export_http_status"] != nil {
		t.Fatalf("final warning fields = %v, want 3 failures and a timeout without a stale HTTP status", last)
	}
}

func TestExportQueueCancellation(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	recorder := testRecorder(t, zap.NewNop(), func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		close(started)
		<-req.Context().Done()
		close(canceled)
		return nil, req.Context().Err()
	})
	ctx := recorder.Context(t.Context())
	_, root := StartTurn(ctx, "in-flight", "")
	root.End(nil)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("export did not start")
	}
	_, root = StartTurn(ctx, "waiting", "")
	root.End(nil)
	deadline, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if err := recorder.queue.Shutdown(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown error = %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel the exporter")
	}
	select {
	case <-recorder.queue.done:
	case <-time.After(time.Second):
		t.Fatal("worker did not shut down")
	}
	if recorder.queue.failed.Load() != 1 || recorder.queue.dropped.Load() != 1 {
		t.Fatal("shutdown did not account for unfinished spans")
	}
}

func TestTracingConfigRejectsCredentialBearingEndpoint(t *testing.T) {
	const secret = "fixture-url-secret"
	for _, endpoint := range []string{
		"http://example.invalid" + tracesPath,
		"https://someone:" + secret + "@example.invalid" + tracesPath,
		"https://example.invalid" + tracesPath + "?key=" + secret,
		"https://example.invalid",
	} {
		recorder, err := New(config.Tracing{
			CaptureContent: true, PublicKey: "public", SecretKey: "secret", Endpoint: endpoint,
		}, "", nil, nil)
		if recorder != nil || err == nil || strings.Contains(err.Error(), secret) {
			t.Fatal("invalid exporter endpoint was accepted or leaked")
		}
	}
}
