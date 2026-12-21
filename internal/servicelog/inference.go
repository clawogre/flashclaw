package servicelog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/generatedid"
)

type logContextKey struct{}
type turnLogKey struct{}

type requestLogKey struct{}

type requestAttempts struct {
	id   string
	next atomic.Uint64
}

func WithLogger(ctx context.Context, logger *zap.Logger) context.Context {
	return context.WithValue(ctx, logContextKey{}, logger)
}

// WithFields binds correlation metadata to subsequent diagnostics without
// installing a logger when the caller has local diagnostics disabled.
func WithFields(ctx context.Context, fields ...zap.Field) context.Context {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return ctx
	}
	return WithLogger(ctx, logger.With(fields...))
}

// Debug records a local diagnostic with the existing log turn, if available.
func Debug(ctx context.Context, message string, fields ...zap.Field) {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return
	}
	if field, ok := ctx.Value(turnLogKey{}).(zap.Field); ok {
		fields = append(fields, field)
	}
	logger.Debug(message, fields...)
}

// InheritLogger restores only the service logger across a context boundary.
func InheritLogger(dst, src context.Context) context.Context {
	if logger, _ := src.Value(logContextKey{}).(*zap.Logger); logger != nil {
		return WithLogger(dst, logger)
	}
	return dst
}

// WithTurn preserves the turn ID through nested work without requiring tracing.
func WithTurn(ctx context.Context, id string) context.Context {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil {
		return ctx
	}
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, turnLogKey{}, zap.String("turn_id", id))
}

func turnField(ctx context.Context) zap.Field {
	if field, ok := ctx.Value(turnLogKey{}).(zap.Field); ok {
		return field
	}
	return zap.String("turn_id", "")
}

// WithRequest assigns one ID to a logical request. Only a retry of the same
// request may reuse the returned context; a new tool round uses a new ID.
func WithRequest(ctx context.Context) context.Context {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil {
		return ctx
	}
	return context.WithValue(ctx, requestLogKey{}, &requestAttempts{id: generatedid.New(generatedid.Request)})
}

// InferenceAttempt describes a single dispatch, including its protocol frames.
// It is owned by the dispatch goroutine. Stream events carry metadata only.
// JSON body records accept text already checked by the provider boundary.
type InferenceAttempt struct {
	log       *zap.Logger
	frames    int
	started   time.Time
	chatUsage *tokenUsage
}

func StartInference(ctx context.Context, backend, operation, model string, bodyBytes, images int, details ...zap.Field) *InferenceAttempt {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil {
		return nil
	}
	debug := logger.Core().Enabled(zap.DebugLevel)
	logUsage := operation == "model.complete" && (logger.Core().Enabled(zap.InfoLevel) || logger.Core().Enabled(zap.WarnLevel))
	if !debug && !logUsage {
		return nil
	}
	request, _ := ctx.Value(requestLogKey{}).(*requestAttempts)
	if request == nil {
		request = &requestAttempts{id: generatedid.New(generatedid.Request)}
	}
	log := logger.With(turnField(ctx), zap.String("request_id", request.id),
		zap.Uint64("attempt", request.next.Add(1)), zap.String("backend", backend), zap.String("operation", operation), zap.String("model", model)).With(details...)
	start := time.Now()
	log.Debug("model request dispatch", zap.Time("event_at", start), zap.Int("request_bytes", bodyBytes), zap.Int("image_count", images))
	if debug && operation == "model.complete" {
		for _, eventID := range takeTickerDispatch(ctx) {
			log.Debug("ticker event model handoff", zap.Int64("event_id", eventID), zap.Time("event_at", start))
		}
	}
	attempt := &InferenceAttempt{log: log, started: start}
	if logUsage {
		attempt.chatUsage = &tokenUsage{gemini: backend == "google-gemini"}
	}
	return attempt
}

// DebugEnabled reports whether detailed dispatch diagnostics are enabled.
func (a *InferenceAttempt) DebugEnabled() bool {
	return a != nil && a.log.Core().Enabled(zap.DebugLevel)
}

func (a *InferenceAttempt) HTTP(status int) {
	if a != nil {
		a.log.Debug("model HTTP response", zap.Time("event_at", time.Now()), zap.Int("http_status", status))
	}
}

// StreamFrame records one protocol event when its delimiter is read, not one
// network read. Normalize unknown event types to avoid copying arbitrary wire
// data into log fields which are supposed to be protocol metadata.
func (a *InferenceAttempt) StreamFrame(at time.Time, kind string, bytes int) {
	if !a.DebugEnabled() {
		return
	}
	switch {
	case kind == "done" || kind == "error" || kind == "malformed" || kind == "rejected" || kind == "gemini_data" || kind == "gemini_usage" || kind == "ping":
	case len(kind) <= 64 && (strings.HasPrefix(kind, "response.") || strings.HasPrefix(kind, "message_") || strings.HasPrefix(kind, "content_block_")) &&
		!strings.ContainsFunc(kind, func(r rune) bool { return (r < 'a' || r > 'z') && r != '_' && r != '.' }):
	default:
		kind = "unknown"
	}
	a.frames++
	a.log.Debug("model stream frame",
		zap.Time("arrived_at", at), zap.Int("sequence", a.frames), zap.String("frame_type", kind), zap.Int("data_bytes", bytes),
	)
}

// Usage accepts provider counters but never copies arbitrary response fields.
func (a *InferenceAttempt) Usage(raw []byte) {
	if a == nil || len(raw) == 0 {
		return
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(raw, &data) != nil {
		return
	}
	if a.chatUsage != nil {
		a.chatUsage.observe(data)
	}
	if !a.DebugEnabled() {
		return
	}
	fields := []zap.Field{zap.Time("event_at", time.Now())}
	for _, key := range []string{"input_tokens", "output_tokens", "prompt_tokens", "completion_tokens", "total_tokens",
		"promptTokenCount", "candidatesTokenCount", "cachedContentTokenCount", "thoughtsTokenCount", "toolUsePromptTokenCount", "totalTokenCount"} {
		var value *int64
		if json.Unmarshal(data[key], &value) == nil && value != nil {
			fields = append(fields, zap.Int64(key, *value))
		}
	}
	if len(fields) > 1 {
		a.log.Debug("model usage received", fields...)
	}
}

// UpstreamCompletion records protocol completion independently of local validation.
// field and value must be protocol metadata, not raw response text.
func (a *InferenceAttempt) UpstreamCompletion(at time.Time, field, value string) {
	if a != nil {
		a.log.Debug("model upstream completion", zap.Time("event_at", at), zap.String("field", field), zap.String("value", value))
	}
}

func (a *InferenceAttempt) Finish(phase, reason string, err error) {
	if a == nil {
		return
	}
	at := time.Now()
	if err == nil && a.chatUsage != nil {
		a.chatUsage.log(a.log, at)
	}
	outcome := "success"
	switch {
	case errors.Is(err, context.Canceled):
		outcome = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "deadline_exceeded"
	case err != nil:
		outcome = "failed"
	}
	a.log.Debug("model request finished", zap.Time("event_at", at), zap.String("outcome", outcome), zap.String("phase", phase),
		zap.String("reason", reason), zap.String("error_type", fmt.Sprintf("%T", err)), zap.Int("frames", a.frames), zap.Duration("elapsed", at.Sub(a.started)))
}

// JSONBody records a JSON endpoint's body as text so malformed responses and
// exact formatting survive. Only call it with attachment bodies removed.
func (a *InferenceAttempt) JSONBody(direction, contentType, body, outcome string, size int, err error) {
	if a == nil {
		return
	}
	fields := []zap.Field{zap.String("direction", direction), zap.String("content_type", contentType),
		zap.String("outcome", outcome), zap.Int("body_bytes", size), zap.Error(err)}
	if outcome == "complete" {
		fields = append(fields, zap.String("body", body))
	}
	a.log.Debug("model JSON body", fields...)
}

// JSONFailure logs the original transport or parse error before it is mapped
// to an error intended for a chat. No request headers are recorded.
func (a *InferenceAttempt) JSONFailure(phase, outcome string, err error) {
	if a != nil {
		a.log.Debug("model JSON failure", zap.String("phase", phase), zap.String("outcome", outcome), zap.Error(err))
	}
}
