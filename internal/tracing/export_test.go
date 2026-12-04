package tracing

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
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
	}, t.TempDir(), logger, &http.Client{Transport: transport})
	require.NoError(t, err)
	t.Cleanup(recorder.Close)
	return recorder
}

func TestOTLPDeliveryRetriesOriginalObservation(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	var rows [][]byte
	recorder := testRecorder(t, zap.New(core), func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		z, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		rows = append(rows, body)
		w := httptest.NewRecorder()
		switch len(rows) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.Header().Set("Content-Type", "application/x-protobuf")
			packet, err := proto.Marshal(&collector.ExportTraceServiceResponse{
				PartialSuccess: &collector.ExportTracePartialSuccess{RejectedSpans: 1, ErrorMessage: "private fixture"},
			})
			if err != nil {
				return nil, err
			}
			_, _ = w.Write(packet)
		}
		return w.Result(), nil
	})
	ctx, root := StartTurn(recorder.Context(t.Context()), "request", "")
	g := StartGeneration(ctx, "test", "inference", "model", []byte(`{"model":"model"}`))
	g.End("", "")
	root.End(nil)
	recorder.Close()
	require.Len(t, rows, 4)
	assert.Equal(t, rows[0], rows[1])
	assert.Equal(t, rows[0], rows[2])
	var child, parent collector.ExportTraceServiceRequest
	require.NoError(t, proto.Unmarshal(rows[0], &child))
	require.NoError(t, proto.Unmarshal(rows[3], &parent))
	span := child.ResourceSpans[0].ScopeSpans[0].Spans[0]
	rootSpan := parent.ResourceSpans[0].ScopeSpans[0].Spans[0]
	assert.Equal(t, rootSpan.TraceId, span.TraceId)
	assert.Equal(t, rootSpan.SpanId, span.ParentSpanId)
	assert.Zero(t, logs.Len())
}

func TestOTLPUncompressedEnvelopeSizeLimit(t *testing.T) {
	fifo, release, err := openTraceSpool(t.TempDir(), "", zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(release)
	client := spoolClient{fifo: fifo}
	value := strings.Repeat("x", PayloadLimit)
	for _, tc := range []struct {
		name     string
		lastSize int
		wantErr  bool
	}{
		{"fitting envelope", PayloadLimit - 1024, false},
		{"oversized envelope including protobuf overhead", PayloadLimit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			span := &tracepb.Span{Name: "fixture"}
			for i, size := range []int{PayloadLimit, PayloadLimit, tc.lastSize} {
				require.LessOrEqual(t, size, PayloadLimit)
				span.Attributes = append(span.Attributes, &commonpb.KeyValue{
					Key:   "fixture." + strconv.Itoa(i),
					Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value[:size]}},
				})
			}
			spans := []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{span}}}}}
			row, err := proto.Marshal(&collector.ExportTraceServiceRequest{ResourceSpans: spans})
			require.NoError(t, err)
			if tc.wantErr {
				require.Greater(t, len(row), maxExportBytes)
				require.ErrorIs(t, client.UploadTraces(t.Context(), spans), errRawTraceFieldTooLarge)
				require.Zero(t, fifo.Depth())
				return
			}
			require.LessOrEqual(t, len(row), maxExportBytes)
			require.NoError(t, client.UploadTraces(t.Context(), spans))
			require.EqualValues(t, 1, fifo.Depth())
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			queued, err := fifo.Take(ctx)
			require.NoError(t, err)
			require.True(t, bytes.Equal(row, queued), "queued envelope differs from marshaled protobuf")
		})
	}
}

func TestOTLPSizeRejectionDoesNotRetry(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	calls := 0
	recorder := testRecorder(t, zap.New(core), func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		calls++
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = io.WriteString(w, "private fixture")
		return w.Result(), nil
	})
	_, root := StartTurn(recorder.Context(t.Context()), "request", "")
	root.End(nil)
	recorder.Close()
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, logs.FilterMessage("Langfuse trace did not fit in one field").Len())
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

func TestTraceIngressFullReportsError(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	q := &exportQueue{spans: make(chan sdktrace.ReadOnlySpan, exportQueueSize), logger: zap.New(core)}
	p := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(q))
	for range exportQueueSize + 1 {
		_, span := p.Tracer("fixture").Start(context.Background(), "fixture")
		span.End()
	}
	assert.Len(t, q.spans, exportQueueSize)
	assert.Equal(t, 1, logs.FilterMessage("Langfuse observation ingress enqueue failed").Len())
}
