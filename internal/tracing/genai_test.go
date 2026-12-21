package tracing

import (
	"encoding/hex"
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
	entries := logs.FilterMessage("Turn trace started").All()
	require.Len(t, entries, 1)
	assert.Equal(t, zap.InfoLevel, entries[0].Level)
	assert.Equal(t, map[string]any{"turn_id": "test-turn", "trace_id": id}, entries[0].ContextMap())
	_, nested := StartTurn(ctx, "model.complete", "")
	require.Nil(t, nested)
	g := StartGeneration(ctx, "openai-compatible", "model.complete", "fixture-model", []byte(`{"messages":[{"role":"user","content":"Hi"}]}`))
	g.CaptureResponse(&http.Response{Body: io.NopCloser(strings.NewReader(`{"model":"fixture-response","usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":8}},"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Hello"}}]}`)), ContentLength: -1})
	_, err = io.ReadAll(g.response)
	require.NoError(t, err)
	g.End("", "")
	turn.End(nil)
	recorder.Close()
	require.Len(t, spans, 2)
	child, parent := <-spans, <-spans
	assert.Equal(t, hex.EncodeToString(parent.TraceId), id)
	assert.Equal(t, 1, logs.FilterMessage("Turn trace started").Len())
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
	const items = `"output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}]`
	for _, tc := range []struct {
		name, fields, finish string
	}{
		{"complete", `"status":"completed",`, "stop"},
		{"truncated", `"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},`, "length"},
		{"filtered", `"status":"incomplete","incomplete_details":{"reason":"content_filter"},`, "content_filter"},
		{"failed", `"status":"failed",`, "error"},
		{"item only", "", "interrupted"},
		{"conflicting details", `"status":"completed","incomplete_details":{"reason":"max_output_tokens"},`, "interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := "{" + tc.fields + items + "}"
			key, value := genAIOutput(original)
			require.Equal(t, "gen_ai.output.messages", key)
			assert.JSONEq(t, `[{"role":"assistant","parts":[{"type":"text","content":"Hello"}],"finish_reason":"`+tc.finish+`"}]`, value)
		})
	}
}

func TestStandardInputWithToolHistory(t *testing.T) {
	for _, raw := range []string{
		`{"messages":[{"role":"assistant","tool_calls":[{"id":"c1","function":{"name":"lookup","arguments":"{\"n\":7}"}}]},{"role":"tool","tool_call_id":"c1","content":"result"},{"role":"user","content":"next"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`,
		`{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"lookup","input":{"n":7}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"result"},{"type":"text","text":"next"}]}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`,
	} {
		attrs := map[string]string{}
		for _, a := range genAIInput(raw) {
			attrs[string(a.Key)] = a.Value.AsString()
		}
		assert.NotContains(t, attrs, "flashclaw.input")
		assert.JSONEq(t, `[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`, attrs["gen_ai.tool.definitions"])
		assert.JSONEq(t, `[{"role":"assistant","parts":[{"type":"tool_call","id":"c1","name":"lookup","arguments":{"n":7}}]},{"role":"tool","parts":[{"type":"tool_call_response","id":"c1","response":"result"}]},{"role":"user","parts":[{"type":"text","content":"next"}]}]`, attrs["gen_ai.input.messages"])
	}
}

func TestMessagesImageCaptureBoundary(t *testing.T) {
	const request = `{"messages":[{"role":"user","content":[{"type":"text","text":"before"},{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="}},{"type":"text","text":"after"}]}]}`
	spans := make(chan *tracepb.Span, 3)
	r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"otlp"}, Endpoint: "https://collector.example.invalid/traces"}, t.TempDir(), nil, &http.Client{Transport: collectLocalTestSpans(spans)})
	require.NoError(t, err)
	t.Cleanup(r.Close)
	ctx, turn := StartTurn(r.Context(t.Context()), "turn", "fixture")
	for _, name := range []string{"captured", "omitted"} {
		g := StartGeneration(ctx, "fixture", name, "model", nil)
		if name == "captured" {
			g.CaptureRequest([]byte(request))
		} else {
			g.OmitRequest("credential_safety")
		}
		g.End("", "")
	}
	turn.End(nil)
	r.Close()
	require.Len(t, spans, 3)
	var found, omitted bool
	for range 3 {
		sp := <-spans
		attrs := map[string]string{}
		for _, a := range sp.Attributes {
			attrs[a.Key] = a.Value.GetStringValue()
		}
		switch sp.Name {
		case "captured":
			found = true
			assert.JSONEq(t, `[{"role":"user","parts":[{"type":"text","content":"before"},{"type":"blob","modality":"image","mime_type":"image/gif","content":"R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw=="},{"type":"text","content":"after"}]}]`, attrs["gen_ai.input.messages"])
		case "omitted":
			omitted = true
			assert.NotContains(t, attrs, "gen_ai.input.messages")
			assert.NotContains(t, attrs, "flashclaw.input")
			assert.NotContains(t, sp.String(), "R0lGODlh")
			assert.Equal(t, "credential_safety", attrs["flashclaw.input_loss"])
		}
	}
	assert.True(t, found && omitted)
}
