package tracing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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
	if err != nil {
		t.Fatal(err)
	}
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

func TestExportFailureReportsOnlyCounts(t *testing.T) {
	for _, kind := range []string{"HTTP rejection", "OTLP partial success"} {
		t.Run(kind, func(t *testing.T) {
			const secret = "arbitrary fixture response content"
			core, logs := observer.New(zap.WarnLevel)
			recorder := testRecorder(t, zap.New(core), func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				w := httptest.NewRecorder()
				if kind == "HTTP rejection" {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					io.WriteString(w, secret)
				} else {
					w.Header().Set("Content-Type", "application/x-protobuf")
					packet, err := proto.Marshal(&collector.ExportTraceServiceResponse{
						PartialSuccess: &collector.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: secret},
					})
					if err != nil {
						return nil, err
					}
					w.Write(packet)
				}
				return w.Result(), nil
			})
			_, root := StartTurn(recorder.Context(t.Context()), "request", "")
			root.End(nil)
			recorder.Close()
			if recorder.queue.failed.Load() != 1 {
				t.Fatal("failed or partially rejected export was not counted")
			}
			entries := logs.All()
			if len(entries) != 1 || entries[0].Message != "Model trace data loss" ||
				entries[0].ContextMap()["spans_in_failed_exports"] != uint64(1) || len(entries[0].Context) != 3 {
				t.Fatal("missing secret-free loss warning")
			}
		})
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
