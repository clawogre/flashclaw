package tracing

import (
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestTurnAndGenerationShareTraceClock(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { _ = provider.Shutdown(t.Context()) })
	recorder := &Recorder{tracer: provider.Tracer("test"), queue: &exportQueue{}}
	ctx, turn := StartTurn(recorder.Context(t.Context()), "turn", "test")
	start := spans.Started()[0].StartTime().Round(0)
	// Drive the turn's projected time well away from the SDK and wall clocks.
	// A missing explicit timestamp would otherwise pass on a stable host clock.
	current := start.Add(time.Hour)
	turn.now = func() time.Time { return current }
	g := StartGeneration(ctx, "test", "inference", "synthetic", nil)
	current = current.Add(3 * time.Millisecond)
	g.FirstEvent()
	current = current.Add(2 * time.Millisecond)
	g.CompletionStarted()
	current = current.Add(4 * time.Millisecond)
	g.End("", "")
	current = current.Add(10 * time.Millisecond)
	Persistence(ctx, "save", "saved")
	current = current.Add(time.Millisecond)
	turn.End(nil)

	ended := spans.Ended()
	if len(ended) != 2 || ended[0].Name() != "inference" || ended[1].Name() != "turn" {
		t.Fatalf("expected completed generation followed by turn, got %v", ended)
	}
	child, root := ended[0], ended[1]
	if child.Parent().SpanID() != root.SpanContext().SpanID() {
		t.Fatal("generation is not a child of the turn")
	}
	inference := start.Add(time.Hour)
	for _, tc := range []struct {
		label     string
		got, want time.Time
	}{
		{"turn start", root.StartTime(), start},
		{"generation start", child.StartTime(), inference},
		{"generation end", child.EndTime(), inference.Add(9 * time.Millisecond)},
		{"turn end", root.EndTime(), inference.Add(20 * time.Millisecond)},
	} {
		if !tc.got.Equal(tc.want) {
			t.Errorf("%s = %v, want %v", tc.label, tc.got, tc.want)
		}
	}
	first, completion := "", ""
	for _, attr := range child.Attributes() {
		switch attr.Key {
		case metadata + "first_event_ms":
			first = attr.Value.AsString()
		case "langfuse.observation.completion_start_time":
			completion = attr.Value.AsString()
		}
	}
	if first != "3" || completion != inference.Add(5*time.Millisecond).UTC().Format(time.RFC3339Nano) {
		t.Errorf("first event ms = %s, completion start = %s", first, completion)
	}
	if events := root.Events(); len(events) != 1 || !events[0].Time.Equal(inference.Add(19*time.Millisecond)) {
		t.Errorf("persistence event did not use the trace clock: %v", events)
	}
}
