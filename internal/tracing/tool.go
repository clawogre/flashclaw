package tracing

import (
	"context"
	"encoding/json"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type toolMetadataOnly struct{}

// WithToolMetadataOnly preserves the provider's payload omission policy.
func WithToolMetadataOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolMetadataOnly{}, true)
}

// StartTool is called at dispatch, not when a model merely requests a tool.
// The result is the tool's model-facing text, never image bytes or a Go error.
func StartTool(ctx context.Context, name, id string) func(string, bool) {
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	t, _ := ctx.Value(turnKey{}).(*Turn)
	if r == nil || !r.genericOTLP || t == nil {
		return nil
	}
	minimal, _ := ctx.Value(toolMetadataOnly{}).(bool)
	attrs := []attribute.KeyValue{attribute.String("gen_ai.operation.name", "execute_tool"), attribute.String("gen_ai.tool.name", name)}
	if !minimal && len(id) <= PayloadLimit {
		attrs = append(attrs, attribute.String("gen_ai.tool.call.id", id))
	}
	_, span := r.tracer.Start(trace.ContextWithSpan(ctx, t.span), "execute_tool "+name, trace.WithTimestamp(t.now()), trace.WithAttributes(sessionAttributes(ctx, attrs)...))
	return func(output string, failed bool) {
		var status struct {
			Error string `json:"error"`
		}
		switch {
		case minimal:
			span.SetAttributes(attribute.String("flashclaw.output_loss", "provider_content_policy"))
		case len(output) > PayloadLimit || !utf8.ValidString(output):
			span.SetAttributes(attribute.String("flashclaw.output_loss", "unavailable"))
		default:
			span.SetAttributes(attribute.String("gen_ai.tool.call.result", output))
		}
		if !failed && len(output) <= PayloadLimit {
			failed = json.Unmarshal([]byte(output), &status) == nil && status.Error != ""
		}
		if failed {
			span.SetStatus(codes.Error, "tool execution failed")
		}
		span.End(trace.WithTimestamp(t.now()))
	}
}
