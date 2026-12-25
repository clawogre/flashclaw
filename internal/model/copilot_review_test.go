package model

import (
	"bytes"
	"compress/gzip"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
	"flashclaw/internal/vision"
)

func copilotSSE(events ...string) string {
	return "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
}

func copilotResponsesText(textJSON string) string {
	return `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":` + textJSON + `}]}]}}`
}

func copilotReviewSession(t *testing.T, inference copilotTransport) *CopilotSession {
	t.Helper()
	session := NewCopilotSession(filepath.Join(t.TempDir(), "state"))
	require.NoError(t, session.saveToken(t.Context(), fixtureCopilotToken))
	session.client.Transport = copilotTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.String() {
		case copilotAccountURL:
			return copilotFixtureResponse(http.StatusOK, "application/json", fixtureCopilotAccount), nil
		case fixtureCopilotOrigin + "/models":
			return copilotFixtureResponse(http.StatusOK, "application/json", fixtureCopilotCatalog), nil
		default:
			return inference(r)
		}
	})
	return session
}

func TestCopilotInferenceTracePreservesRequestBody(t *testing.T) {
	const escaped = `"fixture-copilot-\u0073ecret"`
	const marker = "private-fixture-upstream-diagnostic"
	for _, tc := range []struct {
		name, request, response, loss, inputLoss string
		status                                   int
		capture, success                         bool
	}{
		{"safe preview", "fixture input", copilotSSE(
			`{"type":"ignored.event","literal":"`+fixtureCopilotToken+`","escaped":`+escaped+`}`,
			copilotResponsesText(`"fixture output"`)), "untrusted_sse_wire", "", 200, true, true},
		{"literal credential output", "fixture input", copilotSSE(copilotResponsesText(strconv.Quote(fixtureCopilotToken))), "untrusted_sse_wire", "", 200, true, false},
		{"escaped credential output", "fixture input", copilotSSE(copilotResponsesText(escaped)), "untrusted_sse_wire", "", 200, true, false},
		{"credential input", fixtureCopilotToken, copilotSSE(copilotResponsesText(`"fixture output"`)), "untrusted_sse_wire", "", 200, true, true},
		{"escaped credential input", `fixture-copilot-\u0073ecret`, copilotSSE(copilotResponsesText(`"fixture output"`)), "untrusted_sse_wire", "", 200, true, true},
		{"ordinary backslashes", `read C:\work\file.txt`, copilotSSE(copilotResponsesText(`"fixture output"`)), "untrusted_sse_wire", "", 200, true, true},
		{"oversized input", strings.Repeat("x", tracing.PayloadLimit/2), copilotSSE(copilotResponsesText(`"fixture output"`)), "untrusted_sse_wire", "size_limit", 200, true, true},
		{"error body", "fixture input", `{"error":"` + marker + `","token":` + escaped + `}`, "untrusted_error_body", "", 401, true, false},
		{"disabled", "fixture input", copilotSSE(copilotResponsesText(`"fixture output"`)), "", "", 200, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := copilotReviewSession(t, func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				assert.Equal(t, fixtureCopilotOrigin+copilotResponsesPath, r.URL.String())
				assert.Equal(t, "Bearer "+fixtureCopilotToken, r.Header.Get("Authorization"))
				resp := copilotFixtureResponse(tc.status, "text/event-stream", tc.response)
				resp.Header.Set("X-Test-Credential", fixtureCopilotToken)
				return resp, nil
			})
			var generations []map[string]string
			var mu sync.Mutex
			exporter := &http.Client{Transport: copilotTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				z, err := gzip.NewReader(r.Body)
				if err != nil {
					return nil, err
				}
				defer z.Close()
				payload, err := io.ReadAll(z)
				if err != nil {
					return nil, err
				}
				assert.NotContains(t, string(payload), "Bearer "+fixtureCopilotToken)
				assert.NotContains(t, string(payload), "X-Test-Credential")
				assert.False(t, bytes.Contains(payload, []byte(marker)))
				var packet collector.ExportTraceServiceRequest
				if err := proto.Unmarshal(payload, &packet); err != nil {
					return nil, err
				}
				mu.Lock()
				defer mu.Unlock()
				for _, resource := range packet.ResourceSpans {
					for _, scope := range resource.ScopeSpans {
						for _, span := range scope.Spans {
							fields := make(map[string]string)
							for _, field := range span.Attributes {
								fields[field.Key] = field.Value.GetStringValue()
							}
							if fields["langfuse.observation.type"] == "generation" {
								assert.Equal(t, "model.complete", span.Name)
								generations = append(generations, fields)
							}
						}
					}
				}
				return httptest.NewRecorder().Result(), nil
			})}
			recorder, err := tracing.New(config.Tracing{
				CaptureContent: tc.capture, CaptureRawBodies: true, PublicKey: "fixture-public", SecretKey: "fixture-secret",
				Endpoint: "https://trace.invalid/api/public/otel/v1/traces",
			}, t.TempDir(), nil, exporter)
			require.NoError(t, err)
			ctx := t.Context()
			var closeRecorder func()
			if recorder != nil {
				closeRecorder = sync.OnceFunc(recorder.Close)
				t.Cleanup(closeRecorder)
				ctx = recorder.Context(ctx)
			}
			reply, err := session.NewModel("gpt-fixture", "").Complete(ctx, []conversation.Message{{Role: "user", Content: tc.request}})
			if tc.success {
				require.NoError(t, err)
				assert.Equal(t, "fixture output", reply)
			} else {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), marker)
				assert.NotContains(t, err.Error(), fixtureCopilotToken)
			}
			if recorder == nil {
				assert.Empty(t, generations)
				return
			}
			closeRecorder()
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, generations, 1)
			fields := generations[0]
			const metadata = "langfuse.observation.metadata."
			assert.Equal(t, "github-copilot", fields[metadata+"backend"])
			assert.Equal(t, strconv.Itoa(tc.status), fields[metadata+"http_status"])
			assert.Equal(t, tc.loss, fields[metadata+"output_loss"])
			assert.NotContains(t, fields, metadata+"raw_response_gzip_base64")
			assert.Equal(t, tc.inputLoss, fields[metadata+"input_loss"])
			if tc.inputLoss == "" {
				assert.NotEmpty(t, fields[metadata+"raw_request_gzip_base64"])
				assert.Contains(t, fields["langfuse.observation.input"], strconv.Quote(tc.request))
				if !strings.Contains(tc.request, fixtureCopilotToken) {
					assert.NotContains(t, fields["langfuse.observation.input"], fixtureCopilotToken)
				}
			} else {
				assert.Empty(t, fields["langfuse.observation.input"])
				assert.NotContains(t, fields, metadata+"raw_request_gzip_base64")
			}
			if tc.success {
				assert.JSONEq(t, `{"text":"fixture output"}`, fields["langfuse.observation.output"])
			} else {
				assert.Empty(t, fields["langfuse.observation.output"])
			}
		})
	}
}

func TestCopilotRejectsAmbiguousStreamJSON(t *testing.T) {
	const (
		duplicateNested = `{"q":{"x":1,"\u0078":2}}`
		duplicateInput  = `{"x":1,"x":2}`
		responsesCall   = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":`
		claudeStart     = `{"type":"message_start","message":{"role":"assistant","future_field":true}}`
		claudeBlockStop = `{"type":"content_block_stop","index":0}`
		claudeToolStop  = `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`
		claudeStop      = `{"type":"message_stop"}`
	)
	claudeTool := func(block, delta string) string {
		return copilotSSE(claudeStart, block, delta, claudeBlockStop, claudeToolStop, claudeStop)
	}
	for _, tc := range []struct {
		name, model, wire string
		compaction        bool
		want              error
		rejectedArgs      string
	}{
		{"responses duplicate event type", "gpt-fixture", copilotSSE(strings.Replace(copilotResponsesText(`"fixture output"`), `"type":`, `"type":"ignored","type":`, 1)), true, errCopilotStream, ""},
		{"responses duplicate content text", "gpt-fixture", copilotSSE(copilotResponsesText(`"first","\u0074ext":"second"`)), true, errCopilotStream, ""},
		{"responses duplicate nested arguments", "gpt-fixture", copilotSSE(responsesCall + strconv.Quote(duplicateNested) + `}]}}`), false, errInvalidOpenAIToolCall, duplicateNested},
		{"compaction duplicate nested arguments", "gpt-fixture", copilotSSE(responsesCall + strconv.Quote(duplicateNested) + `}]}}`), true, errInvalidOpenAIToolCall, ""},
		{"claude duplicate stop reason", "claude-fixture", copilotSSE(claudeStart, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"summary"}}`, claudeBlockStop, `{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_reason":"end_turn"}}`, claudeStop), true, errCopilotStream, ""},
		{"claude duplicate block input", "claude-fixture", claudeTool(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"x":1,"x":2}}}`, `{"type":"ping"}`), false, errCopilotStream, ""},
		{"claude duplicate assembled arguments", "claude-fixture", claudeTool(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1,\"x\":2}"}}`), false, errInvalidOpenAIToolCall, duplicateInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := copilotReviewSession(t, func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				return copilotFixtureResponse(http.StatusOK, "text/event-stream", tc.wire), nil
			})
			backend := session.NewModel(tc.model, "")
			stub := &openAIToolStub{}
			backend.tools = stub
			var reports [][2]string
			ctx := tools.WithInvalidToolCallSink(t.Context(), func(name, arguments string) {
				reports = append(reports, [2]string{name, arguments})
			})
			var result string
			var err error
			if tc.compaction {
				result, err = backend.Summarize(ctx, "fixture compaction input")
			} else {
				result, err = backend.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture input"}})
			}
			require.ErrorIs(t, err, tc.want)
			assert.Empty(t, result)
			assert.Empty(t, stub.calls)
			if tc.rejectedArgs == "" {
				assert.Empty(t, reports)
			} else {
				assert.Equal(t, [][2]string{{"lookup", tc.rejectedArgs}}, reports)
			}
		})
	}
}

func TestCopilotStreamAllowsUnknownFields(t *testing.T) {
	backend := &copilotInference{endpoint: copilotResponsesPath, token: fixtureCopilotToken}
	wire := copilotSSE(`{"type":"new.event","unknown":{"n":1}}`,
		strings.Replace(copilotResponsesText(`"fixture output"`), `"status":`, `"extra":{"field":true},"status":`, 1))
	choice, err := backend.readStream(strings.NewReader(wire), nil, false, nil)
	require.NoError(t, err)
	assert.Equal(t, "fixture output", choice.Message.Content)
}

func TestCopilotLargeMemoryStreamAndChatLimit(t *testing.T) {
	output := "first " + strings.Repeat("x", 16<<20) + " last"
	for _, model := range []string{"gpt-fixture", "claude-fixture"} {
		t.Run(model, func(t *testing.T) {
			text := strconv.Quote(output)
			var wire string
			if model == "claude-fixture" {
				wire = copilotSSE(
					`{"type":"message_start","message":{"role":"assistant"}}`,
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":`+text+`}}`,
					`{"type":"content_block_stop","index":0}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
					`{"type":"message_stop"}`)
			} else {
				wire = copilotSSE(copilotResponsesText(text))
			}
			calls := 0
			session := copilotReviewSession(t, func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				calls++
				return copilotFixtureResponse(http.StatusOK, "text/event-stream", wire), nil
			})
			adapter := session.NewModel(model, "")
			got, err := adapter.SummarizeMemory(t.Context(), "month", "fixture memory input")
			require.NoError(t, err)
			require.True(t, got == output, "memory stream changed the output")
			_, err = adapter.Complete(t.Context(), []conversation.Message{{Role: "user", Content: "fixture chat input"}})
			require.ErrorIs(t, err, errCopilotStream)
			require.Equal(t, 2, calls)
		})
	}
}

func TestCopilotVisualChatIgnoresLocalTokenEstimate(t *testing.T) {
	var pixels bytes.Buffer
	require.NoError(t, png.Encode(&pixels, image.NewGray(image.Rect(0, 0, 8, 8))))
	img, err := vision.Read(&pixels)
	require.NoError(t, err)
	ctx := conversation.WithModelImage(t.Context(), img)
	calls := 0
	session := copilotReviewSession(t, func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		calls++
		assert.Equal(t, "true", r.Header.Get("Copilot-Vision-Request"))
		return copilotFixtureResponse(http.StatusOK, "text/event-stream", copilotSSE(copilotResponsesText(`"fixture response"`))), nil
	})
	transport := session.client.Transport
	session.client.Transport = copilotTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == fixtureCopilotOrigin+"/models" {
			catalog := strings.Replace(fixtureCopilotCatalog, `"streaming":true,"tool_calls":true`, `"streaming":true,"tool_calls":true,"vision":true`, 1)
			return copilotFixtureResponse(http.StatusOK, "application/json", catalog), nil
		}
		return transport.RoundTrip(r)
	})
	adapter := session.NewModel("gpt-fixture", "").WithImageRequestBudget(ImageRequestBudget{ChatTokenBudget: 400_000})
	adapter.textCounter = func(string) (int64, bool) { return 400_001, true }
	messages := []conversation.Message{{Role: "user", Content: "fixture photo"}}
	_, err = adapter.Complete(ctx, messages)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}
