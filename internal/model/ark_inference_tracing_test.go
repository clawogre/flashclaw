package model

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"git.wolfogre.com/clawogre/flashclaw/internal/config"
	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

func TestArkInferenceContentTracing(t *testing.T) {
	const apiKey = "synthetic-ark-inference-key"
	for _, tc := range []struct {
		name, response string
		status         int
	}{
		{"success", " \n" + `{"choices":[{"message":{"role":"assistant","content":"fixture reply"}}]}` + "\n", http.StatusOK},
		{"upstream error", `{"error":{"message":"private fixture response"}}`, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []byte
			inference := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
				var err error
				sent, err = io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				w := httptest.NewRecorder()
				w.Header().Set("X-Fixture-Header", "synthetic-response-header-value")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
				return w.Result(), nil
			})}
			var mu sync.Mutex
			var generations []map[string]string
			exporter := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				z, err := gzip.NewReader(r.Body)
				if err != nil {
					return nil, err
				}
				defer z.Close()
				body, err := io.ReadAll(z)
				if err != nil {
					return nil, err
				}
				assert.False(t, bytes.Contains(body, []byte(apiKey)))
				assert.False(t, bytes.Contains(body, []byte("synthetic-response-header-value")))
				var packet collector.ExportTraceServiceRequest
				if err := proto.Unmarshal(body, &packet); err != nil {
					return nil, err
				}
				mu.Lock()
				defer mu.Unlock()
				for _, resource := range packet.ResourceSpans {
					for _, scope := range resource.ScopeSpans {
						for _, span := range scope.Spans {
							if span.Name != "model.complete" {
								continue
							}
							fields := make(map[string]string)
							for _, field := range span.Attributes {
								fields[field.Key] = field.Value.GetStringValue()
							}
							generations = append(generations, fields)
						}
					}
				}
				return httptest.NewRecorder().Result(), nil
			})}
			recorder, err := tracing.New(config.Tracing{
				CaptureContent: true,
				Endpoint:       "https://trace.invalid/api/public/otel/v1/traces",
				PublicKey:      "fixture-public",
				SecretKey:      "fixture-secret",
			}, t.TempDir(), nil, exporter)
			require.NoError(t, err)
			closeRecorder := sync.OnceFunc(recorder.Close)
			t.Cleanup(closeRecorder)

			backend, err := NewArkPlanInference("fixture-model", apiKey, testPrompt, inference)
			require.NoError(t, err)
			ctx, turn := tracing.StartTurn(recorder.Context(t.Context()), "chat", "fixture-ark-turn")
			reply, err := backend.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture input"}})
			turn.End(err)
			closeRecorder()

			if tc.status == http.StatusOK {
				require.NoError(t, err)
				assert.Equal(t, "fixture reply", reply)
			} else {
				require.EqualError(t, err, "model HTTP status 503")
			}
			require.NotEmpty(t, sent)
			require.Len(t, generations, 1)
			fields := generations[0]
			assert.Equal(t, "ark-agent-plan", fields["langfuse.observation.metadata.backend"])
			assert.Equal(t, string(sent), fields["langfuse.observation.input"])
			assert.NotContains(t, fields, "langfuse.observation.metadata.raw_request_gzip_base64")
			assert.NotContains(t, fields, "langfuse.observation.metadata.raw_response_gzip_base64")
			var output string
			require.NoError(t, json.Unmarshal([]byte(fields["langfuse.observation.output"]), &output))
			assert.Equal(t, tc.response, output)
		})
	}
}
