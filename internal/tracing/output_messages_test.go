package tracing

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
)

func TestOTLPMessageInterop(t *testing.T) {
	t.Run("response parts", func(t *testing.T) {
		key, data := genAIContent(true, `{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"Public summary"}],"encrypted_content":"opaque-fixture"},{"type":"function_call","name":"lookup","call_id":"c1","arguments":"{\"count\":9007199254740993}"},{"type":"addon","nested":{"revision":2}},{"type":"reasoning","summary":[]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done"}]}]}`)
		require.Equal(t, "gen_ai.output.messages", key)
		var msgs []struct {
			Parts  []json.RawMessage
			Finish string `json:"finish_reason"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &msgs))
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].Parts, 5)
		want := []string{`{"type":"reasoning","content":"Public summary"}`, `{"type":"tool_call","id":"c1","name":"lookup","arguments":{"count":9007199254740993}}`, `{"type":"provider_item","data":{"type":"addon","nested":{"revision":2}}}`, `{"type":"reasoning","content":"","summary_status":"not_returned"}`, `{"type":"text","content":"Done"}`}
		for i, v := range want {
			assert.JSONEq(t, v, string(msgs[0].Parts[i]))
		}
		assert.NotContains(t, data, "opaque-fixture")
		assert.Contains(t, data, "9007199254740993")
	})
	t.Run("tool only", func(t *testing.T) {
		key, data := genAIContent(true, `{"status":"completed","output":[{"type":"function_call","name":"lookup","call_id":"c1","arguments":"{}"}]}`)
		require.Equal(t, "gen_ai.output.messages", key)
		assert.JSONEq(t, `[{"role":"assistant","finish_reason":"tool_call","parts":[{"type":"tool_call","name":"lookup","id":"c1","arguments":{}}]}]`, data)
	})
	t.Run("partial output", func(t *testing.T) {
		key, data := genAIContent(true, `{"output":[{"type":"reasoning","id":"p"},{"type":"message","id":"m"}],"streamed_parts":[{"kind":"reasoning_summary_text","item_id":"p","value":"Public fragment"},{"kind":"output_text","item_id":"m","value":"Partial text"}]}`)
		require.Equal(t, "gen_ai.output.messages", key)
		assert.JSONEq(t, `[{"role":"assistant","finish_reason":"interrupted","parts":[{"type":"reasoning","content":"Public fragment"},{"type":"text","content":"Partial text"}]}]`, data)
	})
	t.Run("partial output without completed items", func(t *testing.T) {
		key, data := genAIContent(true, `{"streamed_parts":[{"kind":"output_text","value":"first"},{"kind":"output_text","value":"second"}]}`)
		require.Equal(t, "gen_ai.output.messages", key)
		assert.JSONEq(t, `[{"role":"assistant","finish_reason":"interrupted","parts":[{"type":"text","content":"first"},{"type":"text","content":"second"}]}]`, data)
	})
	t.Run("terminal status with supplemental text", func(t *testing.T) {
		key, data := genAIContent(true, `{"status":"completed","streamed_parts":[{"kind":"output_text","value":"from stream"}]}`)
		require.Equal(t, "gen_ai.output.messages", key)
		assert.JSONEq(t, `[{"role":"assistant","parts":[{"type":"text","content":"from stream"}],"finish_reason":"stop"}]`, data)
	})
	t.Run("visible refusal", func(t *testing.T) {
		for _, c := range []struct{ content, parts string }{{"null", `[{"type":"refusal","content":"Not available"}]`}, {`"Notice"`, `[{"type":"text","content":"Notice"},{"type":"refusal","content":"Not available"}]`}} {
			key, data := genAIContent(true, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":`+c.content+`,"refusal":"Not available"}}]}`)
			require.Equal(t, "gen_ai.output.messages", key)
			assert.JSONEq(t, `[{"role":"assistant","finish_reason":"stop","parts":`+c.parts+`}]`, data)
		}
	})
	t.Run("acknowledgement", func(t *testing.T) {
		for _, rejected := range []int64{0, 3} {
			r := &collector.ExportTraceServiceResponse{PartialSuccess: &collector.ExportTracePartialSuccess{RejectedSpans: rejected, ErrorMessage: "example diagnostic"}}
			wire, err := proto.Marshal(r)
			require.NoError(t, err)
			wrapped, err := json.Marshal(map[string]string{"body": string(wire)})
			require.NoError(t, err)
			for _, data := range [][]byte{wire, wrapped} {
				err := checkExportResponse("application/x-protobuf", data)
				if rejected > 0 {
					assert.Error(t, err)
				} else {
					assert.NoError(t, err)
				}
			}
		}
		for _, s := range []string{`{"body":null}`, `{"body":42}`, `{"body":"","partialSuccess":{"rejectedSpans":1}}`, `{"body":"garbage"}`, `oops`, `{"error":"not accepted"}`} {
			assert.Error(t, checkExportResponse("application/x-protobuf", []byte(s)))
		}
		assert.Error(t, checkExportResponse("application/json", []byte(`{"partialSuccess":{"rejectedSpans":"2"}}`)))
		assert.NoError(t, checkExportResponse("application/json", []byte(`{}`)))
	})
	t.Run("tool spans", func(t *testing.T) {
		spans := make(chan *tracepb.Span, 4)
		r, err := New(config.Tracing{CaptureContent: true, Outputs: []string{"otlp"}, Endpoint: "https://example.invalid/traces"}, t.TempDir(), nil, &http.Client{Transport: collectLocalTestSpans(spans)})
		require.NoError(t, err)
		t.Cleanup(r.Close)
		ctx, turn := StartTurn(r.Context(t.Context()), "turn", "fixture")
		StartTool(ctx, "lookup", "one")(`{"result":"ok"}`, false)
		StartTool(ctx, "lookup", "two")(`{"error":"not found"}`, false)
		StartTool(WithToolMetadataOnly(ctx), "lookup", "omitted")("private fixture", false)
		turn.End(nil)
		r.Close()
		require.Len(t, spans, 4)
		a, b, c, root := <-spans, <-spans, <-spans, <-spans
		for _, s := range []*tracepb.Span{a, b, c} {
			assert.Equal(t, root.TraceId, s.TraceId)
			assert.Equal(t, root.SpanId, s.ParentSpanId)
			assert.Equal(t, "execute_tool lookup", s.Name)
		}
		attrs := func(s *tracepb.Span) map[string]string {
			m := map[string]string{}
			for _, a := range s.Attributes {
				m[a.Key] = a.Value.GetStringValue()
			}
			return m
		}
		assert.Equal(t, "one", attrs(a)["gen_ai.tool.call.id"])
		assert.Equal(t, `{"result":"ok"}`, attrs(a)["gen_ai.tool.call.result"])
		assert.Equal(t, "two", attrs(b)["gen_ai.tool.call.id"])
		assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, b.Status.GetCode())
		assert.Equal(t, `{"error":"not found"}`, attrs(b)["gen_ai.tool.call.result"])
		assert.NotContains(t, attrs(c), "gen_ai.tool.call.result")
		assert.NotContains(t, attrs(c), "gen_ai.tool.call.id")
	})
}
