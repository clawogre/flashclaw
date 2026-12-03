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
	"sync/atomic"
	"time"
	"unicode"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
)

const (
	tracesPath      = "/api/public/otel/v1/traces"
	defaultEndpoint = "https://jp.cloud.langfuse.com" + tracesPath
	metadata        = "langfuse.observation.metadata."
	traceName       = "langfuse.trace.name"
)

type Recorder struct {
	provider     *sdktrace.TracerProvider
	tracer       trace.Tracer
	queue        *exportQueue
	client       *http.Client
	secrets      []string
	nameScrubber scrubber
	deployment   []attribute.KeyValue
}

// New returns nil when content tracing is disabled. The optional HTTP client
// allows a local transport in tests. Creating the exporter does not dial it.
func New(cfg config.Tracing, workspace string, logger *zap.Logger, client *http.Client, secrets ...string) (*Recorder, error) {
	return NewWithData(cfg, workspace, "", "", logger, client, secrets...)
}

func NewWithData(cfg config.Tracing, workspace, dataDir, buildVersion string, logger *zap.Logger, client *http.Client, secrets ...string) (*Recorder, error) {
	if !cfg.CaptureContent {
		return nil, nil
	}
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawPath != "" || !strings.HasSuffix(u.Path, tracesPath) {
		return nil, errors.New("tracing.endpoint must be an HTTPS OTLP traces URL ending in /api/public/otel/v1/traces without credentials, query or fragment")
	}
	if !validKey(cfg.PublicKey) || !validKey(cfg.SecretKey) || strings.Contains(cfg.PublicKey, ":") {
		return nil, errors.New("tracing.public_key and tracing.secret_key must be valid single-line Langfuse keys")
	}
	auth := base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey + ":" + cfg.SecretKey))
	transport := &http.Transport{ForceAttemptHTTP2: true, IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 1, MaxResponseHeaderBytes: 64 << 10}
	httpClient := http.Client{Transport: transport}
	if client != nil {
		httpClient = *client
	}
	httpClient.Transport = exportHTTPTransport{transport: httpClient.Transport}
	httpClient.Timeout = exportTimeout
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if logger == nil {
		logger = zap.NewNop()
	}
	fifo, release, err := openTraceSpool(workspace, dataDir, logger)
	if err != nil {
		return nil, err
	}
	var archive *payloadArchive
	if cfg.ArchiveDir != "" {
		archive = openArchive(cfg.ArchiveDir, workspace)
		if archive == nil {
			logger.Warn("Model trace archive unavailable", zap.String("reason", "archive_invalid"))
		}
	}
	queue := newExportQueue(fifo, release, func(ctx context.Context, row []byte) error {
		return uploadOTLP(ctx, &httpClient, endpoint, auth, row)
	}, logger, archive)
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "flashclaw"))),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithRawSpanLimits(sdktrace.SpanLimits{
			AttributeValueLengthLimit: -1, AttributeCountLimit: -1, EventCountLimit: -1, AttributePerEventCountLimit: -1,
		}),
		sdktrace.WithSpanProcessor(queue),
	)
	secrets = append([]string{cfg.PublicKey, cfg.SecretKey, auth}, secrets...)
	hostname, _ := os.Hostname()
	return &Recorder{provider: provider, tracer: provider.Tracer("flashclaw"), queue: queue, client: &httpClient,
		secrets: secrets, nameScrubber: newScrubber(secrets), deployment: deploymentAttributes(buildVersion, hostname)}, nil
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

// CleanTraceName bounds a display label and scrubs it before persisting or exporting it.
func CleanTraceName(ctx context.Context, name string) string {
	return cleanTraceName(ctx, name, 160)
}

func cleanTraceName(ctx context.Context, name string, limit int) string {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	if recorder == nil || name == "" {
		return ""
	}
	name = recorder.nameScrubber.Text(name)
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
	name = recorder.nameScrubber.Text(strings.Join(strings.Fields(name), " "))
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
	defer r.client.CloseIdleConnections()
	if err := r.provider.Shutdown(ctx); err != nil {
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
}

// StartTurn opens a logical request only if one is not already in scope. The
// owner gets a non-nil handle; nested entry points leave its lifetime alone.
func StartTurn(ctx context.Context, kind, id string) (context.Context, *Turn) {
	return StartTurnWithName(ctx, kind, id, "")
}

// StartTurnWithName overrides the Langfuse trace label without renaming the root span.
func StartTurnWithName(ctx context.Context, kind, id, name string) (context.Context, *Turn) {
	return StartTurnWithNameSuffix(ctx, kind, id, name, "")
}

// StartTurnWithNameSuffix reserves space for a trusted ASCII suffix in the trace label.
func StartTurnWithNameSuffix(ctx context.Context, kind, id, name, suffix string) (context.Context, *Turn) {
	recorder, _ := ctx.Value(recorderKey{}).(*Recorder)
	if recorder == nil || ctx.Value(turnKey{}) != nil {
		return ctx, nil
	}
	start := time.Now()
	// Project every timestamp from the same wall-clock anchor using monotonic
	// elapsed time. A later wall-clock change must not reorder related spans.
	now := func() time.Time { return start.Add(time.Since(start)) }
	ctx, span := recorder.tracer.Start(ctx, kind, trace.WithNewRoot(), trace.WithTimestamp(start), trace.WithAttributes(recorder.deployment...))
	if id == "" {
		id = span.SpanContext().TraceID().String()
	}
	if name = cleanTraceName(ctx, name, max(0, 160-len(suffix))); name == "" {
		name = kind
	} else {
		name += suffix
	}
	span.SetAttributes(attribute.String(metadata+"turn_id", id), attribute.String(traceName, name))
	turn := &Turn{span: span, now: now, id: id, name: name}
	return context.WithValue(ctx, turnKey{}, turn), turn
}

func (t *Turn) End(err error) {
	if t == nil {
		return
	}
	finished := t.now()
	if err != nil {
		t.span.SetStatus(codes.Error, "request_failed")
	}
	t.span.End(trace.WithTimestamp(finished))
}

// Persistence annotates the existing turn with a fixed operation and result.
func Persistence(ctx context.Context, operation, outcome string) {
	if t, _ := ctx.Value(turnKey{}).(*Turn); t != nil {
		t.span.AddEvent(operation, trace.WithTimestamp(t.now()), trace.WithAttributes(attribute.String("outcome", outcome)))
	}
}
