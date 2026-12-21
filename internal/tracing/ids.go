package tracing

import (
	"context"
	"crypto/rand"

	"go.opentelemetry.io/otel/trace"

	"flashclaw/internal/generatedid"
)

// The SDK asks for both IDs at a root, but only a new span ID for children.
type traceIDs struct{}

func (g traceIDs) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	id := trace.TraceID(generatedid.NewTraceID())
	return id, g.NewSpanID(ctx, id)
}

func (traceIDs) NewSpanID(context.Context, trace.TraceID) trace.SpanID {
	var id trace.SpanID
	for !id.IsValid() {
		_, _ = rand.Read(id[:]) // crypto/rand.Read always fills the buffer.
	}
	return id
}
