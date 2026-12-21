package tracing

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/config"
)

func TestGenericOTLPExport(t *testing.T) {
	const endpoint = "https://collector.example.invalid/custom/path"
	const header = "Synthetic fixture credential"
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	cfg := config.Tracing{CaptureContent: true, Outputs: []string{"local", "otlp"}, Endpoint: endpoint, Headers: map[string]string{"X-Fixture-Auth": header}}
	spans := make(chan *tracepb.Span, 4)
	core, logs := observer.New(zap.DebugLevel)
	var headers []http.Header
	client := &http.Client{Transport: exportTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, endpoint, r.URL.String())
		headers = append(headers, r.Header.Clone())
		return collectLocalTestSpans(spans)(r)
	})}
	recorder, err := New(cfg, t.TempDir(), zap.New(core), client)
	require.NoError(t, err)
	ctx, turn := StartTurn(recorder.Context(t.Context()), "turn", "test-turn")
	assert.False(t, UsesLangfuse(ctx))
	id := TurnTraceID(ctx)
	g := StartGeneration(ctx, "openai-compatible", "model.complete", "fixture-model", []byte(`{"messages":[{"role":"user","content":"Hi"}]}`))
	g.CaptureResponse(&http.Response{Body: io.NopCloser(strings.NewReader(`{"model":"fixture-response","usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":8}},"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Hello"}}]}`)), ContentLength: -1})
	_, err = io.ReadAll(g.response)
	require.NoError(t, err)
	g.End("", "")
	turn.End(nil)
	recorder.Close()
	require.Len(t, spans, 2)
	child, parent := <-spans, <-spans
	assert.Equal(t, parent.TraceId, child.TraceId)
	assert.Equal(t, parent.SpanId, child.ParentSpanId)
	assert.FileExists(t, localTestPath(t, tmp, "test-turn", id))
	attrs := map[string]string{}
	for _, span := range []*tracepb.Span{parent, child} {
		for _, a := range span.Attributes {
			assert.False(t, strings.HasPrefix(a.Key, "langfuse."))
			assert.NotContains(t, a.Value.String(), header)
			attrs[a.Key] = a.Value.GetStringValue()
			switch a.Key {
			case "gen_ai.usage.input_tokens":
				assert.EqualValues(t, 10, a.Value.GetIntValue())
			case "gen_ai.usage.output_tokens":
				assert.EqualValues(t, 4, a.Value.GetIntValue())
			}
		}
	}
	assert.Contains(t, attrs, "gen_ai.usage.input_tokens")
	assert.Contains(t, attrs, "gen_ai.usage.output_tokens")
	assert.Equal(t, "chat", attrs["gen_ai.operation.name"])
	assert.Equal(t, "fixture-model", attrs["gen_ai.request.model"])
	assert.Equal(t, "fixture-response", attrs["gen_ai.response.model"])
	assert.JSONEq(t, `[{"role":"user","parts":[{"type":"text","content":"Hi"}]}]`, attrs["gen_ai.input.messages"])
	assert.JSONEq(t, `[{"role":"assistant","parts":[{"type":"text","content":"Hello"}],"finish_reason":"stop"}]`, attrs["gen_ai.output.messages"])
	require.Len(t, headers, 2)
	for _, h := range headers {
		assert.Equal(t, header, h.Get("X-Fixture-Auth"))
		assert.Empty(t, h.Get("Authorization"))
		assert.Empty(t, h.Get("X-Langfuse-Ingestion-Version"))
		assert.Equal(t, "gzip", h.Get("Content-Encoding"))
		assert.Equal(t, "application/x-protobuf", h.Get("Content-Type"))
	}
	for _, entry := range logs.All() {
		data, err := json.Marshal(entry.ContextMap())
		require.NoError(t, err)
		assert.NotContains(t, string(data), header)
		assert.NotContains(t, entry.Message, header)
	}
	for _, change := range []func(*config.Tracing){func(c *config.Tracing) { c.Endpoint = "" }, func(c *config.Tracing) { c.Outputs = []string{"otlp", "langfuse"} }, func(c *config.Tracing) { c.Headers = map[string]string{"X-Fixture": header + "\n"} }, func(c *config.Tracing) { c.Headers = map[string]string{"content-type": header} }} {
		bad := cfg
		change(&bad)
		_, err := New(bad, t.TempDir(), nil, client)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), header)
	}
}

func TestGenAIContentPreservesEnvelope(t *testing.T) {
	const tools = `{"messages":[{"role":"user","content":"Hello"}],"tools":[{"type":"function","function":{"name":"fixture_tool","parameters":{"type":"object","properties":{"item":{"type":"string"}}}}}]}`
	key, value := genAIContent(false, tools)
	require.Equal(t, "flashclaw.input", key)
	assert.Equal(t, tools, value)
	const items = `"output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}]`
	for _, tc := range []struct {
		name, fields string
		normal       bool
	}{
		{"complete", `"status":"completed",`, true},
		{"truncated", `"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},`, false},
		{"failed", `"status":"failed",`, false},
		{"item only", "", false},
		{"conflicting details", `"status":"completed","incomplete_details":{"reason":"max_output_tokens"},`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := "{" + tc.fields + items + "}"
			key, value := genAIContent(true, original)
			if !tc.normal {
				require.Equal(t, "gen_ai.output.messages", key)
				finish := "interrupted"
				if tc.name == "failed" {
					finish = "error"
				}
				assert.JSONEq(t, `[{"role":"assistant","parts":[{"type":"text","content":"Hello"}],"finish_reason":"`+finish+`"}]`, value)
				return
			}
			require.Equal(t, "gen_ai.output.messages", key)
			assert.JSONEq(t, `[{"role":"assistant","parts":[{"type":"text","content":"Hello"}],"finish_reason":"stop"}]`, value)
		})
	}
}
