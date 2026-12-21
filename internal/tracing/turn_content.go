package tracing

import (
	"context"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
)

type sessionKey struct{}

// WithConversationSession associates the root and subsequent child spans with
// the persisted conversation. A telemetry lookup must not prevent a reply.
func WithConversationSession(ctx context.Context, resolve func(context.Context) (string, error)) context.Context {
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	t, _ := ctx.Value(turnKey{}).(*Turn)
	if r == nil || !r.genericOTLP || t == nil {
		return ctx
	}
	id, err := resolve(ctx)
	if err != nil || id == "" {
		return ctx
	}
	t.span.SetAttributes(attribute.String("session.id", id))
	return context.WithValue(ctx, sessionKey{}, id)
}

func sessionAttributes(ctx context.Context, attrs []attribute.KeyValue) []attribute.KeyValue {
	if id, ok := ctx.Value(sessionKey{}).(string); ok {
		return append(attrs, attribute.String("session.id", id))
	}
	return attrs
}

// Root content is a channel-level overview, not the model transcript.
func TurnInput(ctx context.Context, text string)  { turnContent(ctx, "input.value", text) }
func TurnOutput(ctx context.Context, text string) { turnContent(ctx, "output.value", text) }

func turnContent(ctx context.Context, key, text string) {
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	t, _ := ctx.Value(turnKey{}).(*Turn)
	if r == nil || !r.genericOTLP || t == nil || text == "" {
		return
	}
	if len(text) > PayloadLimit || !utf8.ValidString(text) {
		return
	}
	t.span.SetAttributes(attribute.String(key, text))
}
