package servicelog

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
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

// Debug records a local diagnostic with the existing log turn, if available.
func Debug(ctx context.Context, message string, fields ...zap.Field) {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return
	}
	if id, _ := ctx.Value(turnLogKey{}).(string); id != "" {
		fields = append(fields, zap.String("turn_id", id))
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
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return ctx
	}
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, turnLogKey{}, id)
}

// WithRequest assigns one ID to a logical request. Only a retry of the same
// request may reuse the returned context; a new tool round uses a new ID.
func WithRequest(ctx context.Context) context.Context {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return ctx
	}
	return context.WithValue(ctx, requestLogKey{}, &requestAttempts{id: rand.Text()})
}

// InferenceAttempt describes a single dispatch, including its protocol frames.
// It is owned by the dispatch goroutine. No wire contents or headers enter this
// metadata logger: attachment bytes and opaque provider fields are not logged.
type InferenceAttempt struct {
	log     *zap.Logger
	frames  int
	started time.Time
}

func StartInference(ctx context.Context, backend, operation, model string, bodyBytes, images int) *InferenceAttempt {
	logger, _ := ctx.Value(logContextKey{}).(*zap.Logger)
	if logger == nil || !logger.Core().Enabled(zap.DebugLevel) {
		return nil
	}
	request, _ := ctx.Value(requestLogKey{}).(*requestAttempts)
	if request == nil {
		request = &requestAttempts{id: rand.Text()}
	}
	turnID, _ := ctx.Value(turnLogKey{}).(string)
	log := logger.With(zap.String("turn_id", turnID), zap.String("request_id", request.id),
		zap.Uint64("attempt", request.next.Add(1)), zap.String("backend", backend), zap.String("operation", operation), zap.String("model", model))
	start := time.Now()
	log.Debug("model request dispatch", zap.Time("event_at", start), zap.Int("request_bytes", bodyBytes), zap.Int("image_count", images))
	return &InferenceAttempt{log: log, started: start}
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
	if a == nil {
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

func (a *InferenceAttempt) Finish(phase, reason string, err error) {
	if a == nil {
		return
	}
	at := time.Now()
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
