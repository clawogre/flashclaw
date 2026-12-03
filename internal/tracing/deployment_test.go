package tracing

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func TestNormalizeEnvironment(t *testing.T) {
	for _, tt := range []struct {
		name, hostname, want string
	}{
		{"legal name", "flashclaw-example-com", "flashclaw-example-com"},
		{"overlapping hostname", "flashclaw.example.com", "flashclaw-example-com"},
		{"legal punctuation", "-flashclaw_2-", "-flashclaw_2-"},
		{"case and non-ASCII", "NODE_2.主机", "node_2---"},
		{"reserved prefix", "Langfuse.Node", "host-langfuse-node"},
		{"exact limit", strings.Repeat("a", 40), strings.Repeat("a", 40)},
		{"truncated", strings.Repeat("a", 41), strings.Repeat("a", 40)},
		{"reserved and truncated", "langfuse-" + strings.Repeat("a", 40), "host-langfuse-" + strings.Repeat("a", 26)},
		{"missing hostname", "", "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeEnvironment(tt.hostname))
		})
	}
}

func TestDeploymentAttributesInOTLPSpans(t *testing.T) {
	for _, tt := range []struct {
		release, hostname, environment string
	}{
		{"v26.12.15", "flashclaw.example.com", "flashclaw-example-com"},
		{"v26.12.16", "flashclaw_2", "flashclaw_2"},
		{"dev", "flashclaw-example-com", "flashclaw-example-com"},
	} {
		t.Run(tt.release, func(t *testing.T) {
			spans := tracetest.NewSpanRecorder()
			provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
			recorder := &Recorder{
				tracer:     provider.Tracer("test"),
				deployment: deploymentAttributes(tt.release, tt.hostname),
			}
			ctx, turn := StartTurn(recorder.Context(t.Context()), "turn", "synthetic")
			generation := StartGeneration(ctx, "test", "inference", "synthetic", nil)
			require.NotNil(t, generation)
			generation.End("", "")
			turn.End(nil)

			client := &deploymentOTLPClient{}
			exporter := otlptrace.NewUnstarted(client)
			require.NoError(t, exporter.ExportSpans(t.Context(), spans.Ended()))
			require.Len(t, client.spans, 1)
			require.Len(t, client.spans[0].ScopeSpans, 1)
			exported := client.spans[0].ScopeSpans[0].Spans
			require.Len(t, exported, 2)
			for _, span := range exported {
				attrs := make(map[string]string)
				for _, attr := range span.Attributes {
					attrs[attr.Key] = attr.Value.GetStringValue()
				}
				assert.Equal(t, tt.release, attrs["langfuse.release"], span.Name)
				assert.Equal(t, tt.environment, attrs["langfuse.environment"], span.Name)
				assert.NotContains(t, attrs, "langfuse.version", span.Name)
				if span.Name == "inference" {
					assert.Equal(t, "generation", attrs["langfuse.observation.type"])
				}
			}
			assert.ElementsMatch(t, []string{"turn", "inference"}, []string{exported[0].Name, exported[1].Name})
		})
	}
}

type deploymentOTLPClient struct {
	spans []*tracepb.ResourceSpans
}

func (*deploymentOTLPClient) Start(context.Context) error { return nil }
func (*deploymentOTLPClient) Stop(context.Context) error  { return nil }
func (c *deploymentOTLPClient) UploadTraces(_ context.Context, spans []*tracepb.ResourceSpans) error {
	c.spans = spans
	return nil
}
