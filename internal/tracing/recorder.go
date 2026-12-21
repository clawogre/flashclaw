// Package tracing records explicitly enabled model content with a private OpenTelemetry provider.
package tracing

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/net/http/httpguts"

	"flashclaw/internal/config"
	"flashclaw/internal/servicelog"
)

const (
	tracesPath      = "/api/public/otel/v1/traces"
	defaultEndpoint = "https://jp.cloud.langfuse.com" + tracesPath
	metadata        = "langfuse.observation.metadata."
	traceName       = "langfuse.trace.name"
)

type Recorder struct {
	logger           *zap.Logger
	genericOTLP      bool
	provider         *sdktrace.TracerProvider
	tracer           trace.Tracer
	queue            *exportQueue
	local            *localSink
	client           *http.Client
	deployment       []attribute.KeyValue
	captureRawBodies bool
}

// New returns nil when content tracing is disabled. The optional HTTP client
// allows a local transport in tests. Creating the exporter does not dial it.
func New(cfg config.Tracing, workspace string, logger *zap.Logger, client *http.Client) (*Recorder, error) {
	return NewWithData(cfg, workspace, "", "", logger, client)
}

func NewWithData(cfg config.Tracing, workspace, dataDir, buildVersion string, logger *zap.Logger, client *http.Client) (*Recorder, error) {
	if !cfg.CaptureContent {
		return nil, nil
	}
	if logger == nil {
		logger = zap.NewNop()
	}
	local, langfuse, otlp := false, cfg.Outputs == nil, false
	if cfg.Outputs != nil && len(cfg.Outputs) == 0 {
		return nil, errors.New("tracing.outputs must contain local, langfuse or otlp")
	}
	for _, output := range cfg.Outputs {
		switch output {
		case "local":
			local = true
		case "langfuse":
			langfuse = true
		case "otlp":
			otlp = true
		default:
			return nil, errors.New("tracing.outputs supports only local, langfuse and otlp")
		}
	}
	if langfuse && otlp {
		return nil, errors.New("tracing.outputs selects more than one remote output")
	}
	r := &Recorder{logger: logger, genericOTLP: otlp, captureRawBodies: cfg.CaptureRawBodies}
	options := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "flashclaw"))),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{
			AttributeValueLengthLimit: -1, AttributeCountLimit: -1, EventCountLimit: -1, AttributePerEventCountLimit: -1,
		}),
	}
	if langfuse || otlp {
		queue, httpClient, err := newRemote(cfg, otlp, workspace, dataDir, logger, client)
		if err != nil {
			return nil, err
		}
		r.queue, r.client = queue, httpClient
		options = append(options, sdktrace.WithSpanProcessor(queue))
		if langfuse {
			hostname, _ := os.Hostname()
			r.deployment = deploymentAttributes(buildVersion, hostname)
		}
	}
	if local {
		r.local = newLocalSink(os.TempDir(), processStartedAt, logger)
	}
	r.provider = sdktrace.NewTracerProvider(options...)
	r.tracer = r.provider.Tracer("flashclaw")
	return r, nil
}

func newRemote(cfg config.Tracing, generic bool, workspace, dataDir string, logger *zap.Logger, client *http.Client) (*exportQueue, *http.Client, error) {
	endpoint, headers, err := remoteTarget(cfg, generic)
	if err != nil {
		return nil, nil, err
	}
	transport := &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 1, MaxResponseHeaderBytes: 64 << 10}
	httpClient := http.Client{Transport: transport}
	if client != nil {
		httpClient = *client
	}
	httpClient.Transport = exportHTTPTransport{transport: httpClient.Transport}
	httpClient.Timeout = exportTimeout
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	fifo, release, err := openTraceSpool(workspace, dataDir, logger)
	if err != nil {
		return nil, nil, err
	}
	queue := newExportQueue(fifo, release, func(ctx context.Context, row []byte) error {
		return uploadOTLP(ctx, &httpClient, endpoint, headers, row)
	}, logger)
	return queue, &httpClient, nil
}

func remoteTarget(cfg config.Tracing, generic bool) (string, http.Header, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if !generic && endpoint == "" {
		endpoint = defaultEndpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") {
		return "", nil, errors.New("tracing.endpoint must be a complete HTTPS traces URL without credentials, query or fragment")
	}
	headers := make(http.Header)
	if !generic {
		if u.RawPath != "" || !strings.HasSuffix(u.Path, tracesPath) {
			return "", nil, errors.New("tracing.endpoint for Langfuse must end in /api/public/otel/v1/traces")
		}
		if !validKey(cfg.PublicKey) || !validKey(cfg.SecretKey) || strings.Contains(cfg.PublicKey, ":") {
			return "", nil, errors.New("tracing.public_key and tracing.secret_key must be valid single-line Langfuse keys")
		}
		headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey+":"+cfg.SecretKey)))
		headers.Set("X-Langfuse-Ingestion-Version", "4")
	} else {
		for k, v := range cfg.Headers {
			if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) {
				return "", nil, errors.New("invalid OTLP request header")
			}
			key := http.CanonicalHeaderKey(k)
			switch key {
			case "Content-Type", "Content-Encoding", "Host", "Content-Length", "Transfer-Encoding", "Connection", "Trailer", "Upgrade", "User-Agent":
				return "", nil, errors.New("OTLP request header conflicts with transport")
			}
			if _, exists := headers[key]; exists {
				return "", nil, errors.New("duplicate OTLP request header")
			}
			headers.Set(key, v)
		}
	}
	return endpoint, headers, nil
}

func validKey(key string) bool {
	return key != "" && len(key) <= 1024 && strings.IndexFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) == -1
}

type recorderKey struct{}

type turnKey struct{}

func (r *Recorder) Context(ctx context.Context) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, r)
}

// Enabled reports whether this context has a content trace recorder.
func Enabled(ctx context.Context) bool {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	return recorder != nil
}

// UsesLangfuse reports whether this context needs Langfuse display labels.
func UsesLangfuse(ctx context.Context) bool {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	return recorder != nil && recorder.queue != nil && !recorder.genericOTLP
}

// CleanTraceName normalizes and bounds a display label before persisting or exporting it.
func CleanTraceName(ctx context.Context, name string) string {
	return cleanTraceName(ctx, name, 160)
}

func cleanTraceName(ctx context.Context, name string, limit int) string {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	if recorder == nil || name == "" {
		return ""
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '\u061c', '\u200e', '\u200f', '\u202a', '\u202b', '\u202c', '\u202d', '\u202e', '\u2066', '\u2067', '\u2068', '\u2069':
			return -1
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, name)
	name = strings.Join(strings.Fields(name), " ")
	n := 0
	for i := range name {
		if n == limit {
			return strings.TrimSpace(name[:i])
		}
		n++
	}
	return name
}

func (r *Recorder) Close() {
	if r == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if r.local != nil {
		r.local.stop()
		defer r.local.wait(ctx)
	}
	if r.client != nil {
		defer r.client.CloseIdleConnections()
	}
	if err := r.provider.Shutdown(ctx); err != nil && r.queue != nil {
		// Close the queue even if the SDK's deadline expired before visiting it.
		_ = r.queue.Shutdown(ctx)
		r.queue.logger.Warn("Model trace shutdown incomplete", zap.Int("queued_spans", len(r.queue.spans)))
	}
}

type Turn struct {
	span     trace.Span
	now      func() time.Time
	id       string
	name     string
	attempts atomic.Int64
	local    *localTrace
	start    time.Time
	history  map[string]string
	mu       sync.Mutex
	ended    bool
}

// StartTurn opens a logical request only if one is not already in scope. The
// owner gets a non-nil handle; nested entry points leave its lifetime alone.
func StartTurn(ctx context.Context, kind, id string) (context.Context, *Turn) {
	return StartTurnWithNameSuffix(ctx, kind, id, "", "")
}

// StartTurnWithNameSuffix overrides the Langfuse trace label without renaming the root span.
// It reserves space for a trusted ASCII suffix in the trace label.
func StartTurnWithNameSuffix(ctx context.Context, kind, id, name, suffix string) (context.Context, *Turn) {
	ctx = servicelog.WithTurn(ctx, id)
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	if recorder == nil || ctx.Value(turnKey{}) != nil {
		return ctx, nil
	}
	return recorder.startTurn(ctx, kind, id, name, suffix, time.Now())
}

func (recorder *Recorder) startTurn(ctx context.Context, kind, id, name, suffix string, start time.Time) (context.Context, *Turn) {
	// Project every timestamp from the same wall-clock anchor using monotonic
	// elapsed time. A later wall-clock change must not reorder related spans.
	now := func() time.Time { return start.Add(time.Since(start)) }
	ctx, span := recorder.tracer.Start(ctx, kind, trace.WithNewRoot(), trace.WithTimestamp(start), trace.WithAttributes(recorder.deployment...))
	traceID := span.SpanContext().TraceID().String()
	if id == "" {
		id = traceID
	}
	if recorder.logger != nil {
		recorder.logger.Info("Turn trace started", zap.String("turn_id", id), zap.String("trace_id", traceID))
	}
	if name = cleanTraceName(ctx, name, max(0, 160-len(suffix))); name == "" {
		name = kind
	} else {
		name += suffix
	}
	if recorder.genericOTLP {
		span.SetAttributes(attribute.String("flashclaw.turn_id", id))
	} else {
		span.SetAttributes(attribute.String(metadata+"turn_id", id), attribute.String(traceName, name))
	}
	turn := &Turn{span: span, now: now, id: id, name: name, start: start}
	if recorder.local != nil {
		turn.local = recorder.local.start(start, id, span.SpanContext(), kind)
	}
	return context.WithValue(ctx, turnKey{}, turn), turn
}

// TurnTraceID reports the trace of the existing logical turn.
func TurnTraceID(ctx context.Context) string {
	if turn, _ := ctx.Value(turnKey{}).(*Turn); turn != nil {
		if id := turn.span.SpanContext().TraceID(); id.IsValid() {
			return id.String()
		}
	}
	return ""
}

func (t *Turn) End(err error) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.ended {
		t.mu.Unlock()
		return
	}
	t.ended = true
	finished := t.now()
	if t.local != nil {
		status := "ok"
		if err != nil {
			status = "error"
		}
		event := localEvent{"status": status, "duration_ms": finished.Sub(t.start).Milliseconds()}
		if len(t.history) != 0 {
			event["history"] = t.history
		}
		t.local.emit("turn.end", finished, t.span.SpanContext(), event)
	}
	t.mu.Unlock()
	if err != nil {
		t.span.SetStatus(codes.Error, "request_failed")
	}
	t.span.End(trace.WithTimestamp(finished))
}

// Persistence annotates the existing turn with a fixed operation and result.
func Persistence(ctx context.Context, operation, outcome string) {
	if t, _ := ctx.Value(turnKey{}).(*Turn); t != nil {
		if t.local != nil && strings.HasPrefix(operation, "history.") {
			t.mu.Lock()
			if !t.ended {
				if t.history == nil {
					t.history = make(map[string]string)
				}
				t.history[strings.TrimPrefix(operation, "history.")] = outcome
			}
			t.mu.Unlock()
		}
		t.span.AddEvent(operation, trace.WithTimestamp(t.now()), trace.WithAttributes(attribute.String("outcome", outcome)))
	}
}
