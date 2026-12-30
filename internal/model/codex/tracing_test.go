package codex

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/model"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
	"flashclaw/internal/tracing"
)

const (
	traceName       = "langfuse.trace.name"
	traceMetadata   = "langfuse.observation.metadata."
	traceInput      = "langfuse.observation.input"
	traceOutput     = "langfuse.observation.output"
	traceParameters = "langfuse.observation.model.parameters"
	traceModel      = "langfuse.observation.model.name"
	traceUsage      = "langfuse.observation.usage_details"
	testPublicKey   = "pk-lf-test-only"
	testSecretKey   = "sk-lf-test-only"
	testBotToken    = "10012345:fake-telegram-token"
	testAPIKey      = "synthetic-model-key-value"
	testAccess      = "synthetic-codex-access"
	testRefresh     = "synthetic-codex-refresh"
	testAccount     = "synthetic-codex-account"
)

type traceSink struct {
	mu    sync.Mutex
	spans []*tracepb.Span
}

func tracedContext(t *testing.T, enabled bool) (context.Context, *tracing.Recorder, *traceSink) {
	t.Helper()
	return tracedContextWithRaw(t, enabled, false)
}

func tracedContextWithRaw(t *testing.T, enabled, raw bool, outputs ...string) (context.Context, *tracing.Recorder, *traceSink) {
	t.Helper()
	sink := &traceSink{}
	client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		user, password, ok := r.BasicAuth()
		if r.Method != http.MethodPost || r.URL.String() != "https://jp.cloud.langfuse.com/api/public/otel/v1/traces" ||
			!ok || user != testPublicKey || password != testSecretKey || r.Header.Get("X-Langfuse-Ingestion-Version") != "4" ||
			r.Header.Get("Content-Type") != "application/x-protobuf" || r.Header.Get("Content-Encoding") != "gzip" ||
			r.Header.Get("X-Unwanted") != "" {
			t.Error("incorrect trace exporter request")
		}
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer z.Close()
		body, err := io.ReadAll(z)
		if err != nil {
			return nil, err
		}
		packet := new(collector.ExportTraceServiceRequest)
		if err := proto.Unmarshal(body, packet); err != nil {
			return nil, err
		}
		for _, secret := range []string{testPublicKey, r.Header.Get("Authorization"), testAccount, "header-only-marker"} {
			if bytes.Contains(body, []byte(secret)) {
				t.Error("trace packet contains a transport credential or header")
			}
		}
		sink.mu.Lock()
		for _, resource := range packet.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				for _, span := range scope.Spans {
					for _, attribute := range span.Attributes {
						switch attribute.Key {
						case traceInput, traceOutput, traceMetadata + "raw_request_gzip_base64", traceMetadata + "raw_response_gzip_base64":
							continue
						}
						for _, secret := range []string{testSecretKey, testAPIKey, testBotToken, testAccess, testRefresh} {
							if strings.Contains(attribute.Value.GetStringValue(), secret) {
								t.Errorf("transport credential found in attribute %q", attribute.Key)
							}
						}
					}
				}
				sink.spans = append(sink.spans, scope.Spans...)
			}
		}
		sink.mu.Unlock()
		return httptest.NewRecorder().Result(), nil
	})}
	recorder, err := tracing.New(config.Tracing{CaptureContent: enabled, Outputs: outputs, CaptureRawBodies: raw, PublicKey: testPublicKey, SecretKey: testSecretKey}, t.TempDir(), zap.NewNop(), client)
	require.NoError(t, err)
	t.Cleanup(recorder.Close)
	return recorder.Context(t.Context()), recorder, sink
}

func assertRawRequest(t *testing.T, span *tracepb.Span, want string) {
	t.Helper()
	request := decodeRawBody(t, attr(span, traceMetadata+"raw_request_gzip_base64"))
	assert.Equal(t, want, string(request))
	assert.Equal(t, want, attr(span, traceInput))
}

func assertNoRawBodies(t *testing.T, span *tracepb.Span) {
	t.Helper()
	for _, a := range span.GetAttributes() {
		assert.NotEqual(t, traceMetadata+"raw_request_gzip_base64", a.Key)
		assert.NotEqual(t, traceMetadata+"raw_response_gzip_base64", a.Key)
	}
}

func decodeRawBody(t *testing.T, field string) []byte {
	t.Helper()
	compressed, err := base64.StdEncoding.DecodeString(field)
	require.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	defer reader.Close()
	body, err := io.ReadAll(reader)
	require.NoError(t, err)
	return body
}

func traceOutputText(t *testing.T, span *tracepb.Span) string {
	t.Helper()
	var out string
	require.NoError(t, json.Unmarshal([]byte(attr(span, traceOutput)), &out))
	return out
}

func attr(span *tracepb.Span, key string) string {
	for _, a := range span.GetAttributes() {
		if a.Key == key {
			return a.Value.GetStringValue()
		}
	}
	return ""
}

func (s *traceSink) snapshot() []*tracepb.Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*tracepb.Span(nil), s.spans...)
}

func traceAttempts(t *testing.T, spans []*tracepb.Span, rootName string, want int) (*tracepb.Span, []*tracepb.Span) {
	t.Helper()
	var root *tracepb.Span
	for _, span := range spans {
		if span.Name == rootName {
			if root != nil || len(span.ParentSpanId) != 0 {
				t.Fatal("logical request does not have one root span")
			}
			root = span
		}
	}
	require.NotNil(t, root, "missing root %q", rootName)
	if got := attr(root, traceName); got != rootName {
		t.Errorf("root trace name = %q, want %q", got, rootName)
	}
	var children []*tracepb.Span
	for _, span := range spans {
		if bytes.Equal(span.TraceId, root.TraceId) && span != root {
			if !bytes.Equal(span.ParentSpanId, root.SpanId) || attr(span, "langfuse.observation.type") != "generation" ||
				attr(span, traceMetadata+"turn_id") == "" || attr(span, traceMetadata+"turn_id") != attr(root, traceMetadata+"turn_id") ||
				span.EndTimeUnixNano < span.StartTimeUnixNano || span.EndTimeUnixNano > root.EndTimeUnixNano {
				t.Fatal("generation has incorrect parent, turn ID, type or timing")
			}
			if got := attr(span, traceName); got != rootName {
				t.Errorf("generation %q trace name = %q, want %q", span.Name, got, rootName)
			}
			children = append(children, span)
		}
	}
	sort.Slice(children, func(i, j int) bool { return children[i].StartTimeUnixNano < children[j].StartTimeUnixNano })
	if len(children) != want {
		t.Fatalf("%s has %d generations, want %d", rootName, len(children), want)
	}
	for i, child := range children {
		if attr(child, traceMetadata+"attempt") != strconv.Itoa(i+1) {
			t.Fatal("generation has incorrect attempt number")
		}
	}
	return root, children
}

func syntheticCodex(t *testing.T, refresh bool, handler http.HandlerFunc) *Model {
	t.Helper()
	state := t.TempDir()
	require.NoError(t, os.Chmod(state, 0700))
	session, err := NewSession(state)
	require.NoError(t, err)
	expires := time.Now().Add(time.Hour)
	if refresh {
		expires = time.Now().Add(-time.Hour)
	}
	require.NoError(t, writePrivate(filepath.Join(state, tokenFile), credentials{Access: testAccess, Refresh: testRefresh, Account: testAccount, Expires: expires}))
	session.client.endpoints = endpoints{auth: "https://upstream.invalid", responses: "https://upstream.invalid/responses"}
	session.client.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})
	p, err := NewModel(session, "gpt-6.2-astra", "workspace fixture prompt", "xhigh")
	require.NoError(t, err)
	return p
}

func sse(w http.ResponseWriter, event map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	body, _ := json.Marshal(event)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", body)
}

func responseEvent(w http.ResponseWriter, output ...map[string]any) {
	sse(w, map[string]any{"type": "response.completed", "response": map[string]any{
		"status": "completed", "model": "returned-model", "output": output,
		"custom_visible": "kept",
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15,
			"input_tokens_details": map[string]int{"cached_tokens": 3}, "output_tokens_details": map[string]int{"reasoning_tokens": 2}},
	}})
}

type tracingTool struct{ arguments string }

func (t *tracingTool) Definitions() []tools.Definition {
	return []tools.Definition{{Name: "read_file", Parameters: json.RawMessage("{}")}}
}

func (t *tracingTool) Execute(_ context.Context, _ string, args string) string {
	t.arguments = args
	return `{"value":"fixture tool result","auth_token":"embedded-test-password"}`
}

func TestTraceCodexAttempts(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "https://wrong.invalid")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Unwanted=header-only-marker")
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	t.Setenv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT", "8")
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	ctx, recorder, sink := tracedContextWithRaw(t, true, false, "local", "langfuse")
	logDir := filepath.Join(temp, "service-log")
	daily, err := servicelog.Open(ctx, logDir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { assert.NoError(t, daily.Close()) }()
	ctx = servicelog.WithLogger(ctx, daily.Logger())
	const compacted = "fixture saved summary"
	const failedState = "routing-token-on-http-error"
	const turnState = "routing-token-from-successful-sse"
	const toolArgs = `{"path":"synthetic.txt","api_key":"embedded-test-password"}`
	access := mockAccess(testAccount)
	var combinedRequests, inferenceRequests int
	var sent []string
	var sessionID string
	provider := syntheticCodex(t, true, func(w http.ResponseWriter, r *http.Request) {
		combinedRequests++
		if r.URL.Path == "/oauth/token" {
			if _, err := fmt.Fprintf(w, `{"access_token":%q,"refresh_token":%q,"expires_in":3600}`, access, testRefresh); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
			return
		}
		inferenceRequests++
		if r.Header.Get("Authorization") != "Bearer "+access {
			t.Error("unexpected synthetic OAuth credential")
		}
		var request map[string]any
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		sent = append(sent, string(body))
		assert.NoError(t, json.Unmarshal(body, &request))
		switch inferenceRequests {
		case 1:
			assert.Empty(t, r.Header.Values("session-id"))
			assert.Empty(t, r.Header.Values(turnStateHeader))
			assert.NotContains(t, request, "prompt_cache_key")
			w.Header().Set(turnStateHeader, "compaction-routing-token")
			assert.Equal(t, conversation.CompactionPrompt, request["instructions"])
			assert.Equal(t, map[string]any{"effort": "xhigh"}, request["reasoning"])
			responseEvent(w, followUpTestAnswer(compacted))
		case 2:
			sessionID = r.Header.Get("session-id")
			assert.NotEmpty(t, sessionID)
			assert.Equal(t, sessionID, request["prompt_cache_key"])
			assert.Empty(t, r.Header.Values(turnStateHeader))
			w.Header().Set(turnStateHeader, failedState)
			reasoning, _ := request["reasoning"].(map[string]any)
			if reasoning["summary"] != "auto" || reasoning["effort"] != "xhigh" {
				t.Error("summary request has wrong settings")
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			if _, err := fmt.Fprintf(w, `{"error":{"code":"rate_limit_exceeded","message":%q}}`, access); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		case 3:
			assert.Equal(t, sessionID, r.Header.Get("session-id"))
			assert.Equal(t, sessionID, request["prompt_cache_key"])
			assert.Empty(t, r.Header.Values(turnStateHeader))
			w.Header().Set(turnStateHeader, turnState)
			reasoning, _ := request["reasoning"].(map[string]any)
			if reasoning["summary"] != "auto" || reasoning["effort"] != "xhigh" {
				t.Error("rate-limit retry changed the reasoning settings")
			}
			sse(w, map[string]any{"type": "response.reasoning_summary_text.done", "item_id": "r1", "summary_index": 0, "text": "returned summary fixture"})
			responseEvent(w, map[string]any{"type": "reasoning", "id": "r1", "encrypted_content": "opaque-reasoning-fixture",
				"summary": []map[string]string{{"type": "summary_text", "text": "returned summary fixture"}}},
				functionCall("lookup", "read_file", toolArgs))
		case 4:
			assert.Equal(t, sessionID, r.Header.Get("session-id"))
			assert.Equal(t, sessionID, request["prompt_cache_key"])
			assert.Equal(t, turnState, r.Header.Get(turnStateHeader))
			raw, _ := json.Marshal(request)
			if !bytes.Contains(raw, []byte("fixture tool result")) || !bytes.Contains(raw, []byte("opaque-reasoning-fixture")) {
				t.Error("tracing changed the actual tool continuation")
			}
			responseEvent(w, followUpTestAnswer("fixture final answer"))
		default:
			t.Error("extra synthetic request")
		}
	})
	stub := new(tracingTool)
	provider.tools = stub
	key := conversation.Key{ChatID: 42}
	_, channels := storetest.Open(t, t.TempDir())
	store := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
	id, err := store.BeginTurn(ctx, key, strings.Repeat("fixture archived history ", 8))
	require.NoError(t, err)
	require.NoError(t, store.FinishTurn(ctx, key, id, "fixture archived reply"))
	session := conversation.New(provider, store, key)
	if result, err := session.Compact(ctx); err != nil || result.Outcome != conversation.CompactionApplied {
		t.Fatalf("compact = %+v, %v", result, err)
	}
	turnCtx, turn := tracing.StartTurn(ctx, "fixture.turn", "synthetic-turn-id")
	var shown []string
	turnCtx = conversation.WithReasoningSummarySink(turnCtx, func(text string) { shown = append(shown, text) })
	batch := []string{"fixture follow-up"}
	turnCtx = conversation.WithUserInputFollowUpSource(turnCtx, func() ([]conversation.UserInput, error) {
		pending := batch
		batch = nil
		return conversationtest.TextInputs(pending...), nil
	})
	reply, err := session.Reply(turnCtx, "fixture question "+testBotToken)
	turn.End(err)
	assert.Equal(t, []string{"returned summary fixture"}, shown, "a returned summary is shown once after a rate-limit retry")
	if err != nil || reply != "fixture final answer" || stub.arguments != toolArgs || combinedRequests != 5 {
		t.Fatalf("unexpected reply or request count (%d), err=%v", combinedRequests, err)
	}
	assertCodexRequestLog(t, logDir)
	recorder.Close()
	spans := sink.snapshot()
	for _, span := range spans {
		raw, err := proto.Marshal(span)
		require.NoError(t, err)
		assert.False(t, bytes.Contains(raw, []byte(failedState)))
		assert.False(t, bytes.Contains(raw, []byte(turnState)))
		assert.False(t, bytes.Contains(raw, []byte("compaction-routing-token")))
		for _, a := range span.Attributes {
			if a.Key != traceInput {
				assert.NotContains(t, a.Value.GetStringValue(), sessionID)
			}
		}
	}
	if len(spans) != 6 {
		t.Fatalf("got %d spans, want two logical requests and four inference POSTs", len(spans))
	}
	root, attempts := traceAttempts(t, spans, "conversation.compact", 1)
	if attempts[0].Name != "model.compaction" || !strings.Contains(attr(attempts[0], traceInput), "fixture archived history") ||
		!strings.Contains(attr(attempts[0], traceOutput), compacted) || len(root.Events) != 1 || root.Events[0].Name != "history.compaction" {
		t.Fatal("compaction generation or persistence event is missing")
	}
	root, attempts = traceAttempts(t, spans, "fixture.turn", 3)
	wantEvents := []string{"history.begin", "history.add_inputs", "history.tool_round", "history.tool_result", "history.finish"}
	if len(root.Events) != len(wantEvents) || attr(root, traceMetadata+"turn_id") != "synthetic-turn-id" {
		t.Fatal("reply persistence did not share the turn")
	}
	for i, event := range root.Events {
		if event.Name != wantEvents[i] {
			t.Fatalf("persistence event %d = %q, want %q", i, event.Name, wantEvents[i])
		}
		if len(event.Attributes) != 1 || event.Attributes[0].Key != "outcome" || event.Attributes[0].Value.GetStringValue() != "saved" {
			t.Fatal("persistence event did not contain just the fixed outcome")
		}
	}
	failed, tool, final := attempts[0], attempts[1], attempts[2]
	for i, attempt := range attempts {
		assert.Equal(t, sent[i+1], attr(attempt, traceInput))
		assertNoRawBodies(t, attempt)
	}
	if failed.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR || attr(failed, traceMetadata+"http_status") != "429" ||
		attr(failed, traceMetadata+"failure_reason") != "rate_limited" || !strings.Contains(attr(failed, traceParameters), `"reasoning.summary":"auto"`) ||
		!strings.Contains(traceOutputText(t, failed), access) {
		t.Fatal("rate-limited generation is missing status, options or original response")
	}
	if params := attr(tool, traceParameters); params != `{"reasoning.effort":"xhigh","reasoning.summary":"auto","store":false,"stream":true,"text.verbosity":"low"}` ||
		!strings.Contains(attr(tool, traceOutput), "returned summary fixture") || !strings.Contains(attr(tool, traceOutput), "synthetic.txt") {
		t.Fatal("retry settings, summary or tool call are incorrect")
	}
	if input := attr(final, traceInput); !strings.Contains(input, compacted) || !strings.Contains(input, "workspace fixture prompt") ||
		!strings.Contains(input, "fixture tool result") || strings.Contains(input, "fixture archived history") {
		t.Fatal("final input did not capture the actual compacted history and tool continuation")
	}
	if attr(final, traceMetadata+"first_event_ms") == "" || attr(final, "langfuse.observation.completion_start_time") == "" ||
		attr(final, traceUsage) != `{"input":7,"input_cached_tokens":3,"output":3,"output_reasoning_tokens":2,"total":15}` ||
		attr(final, traceModel) != "returned-model" || !strings.Contains(attr(final, traceOutput), "custom_visible") {
		t.Fatal("final generation is missing model, usage, timing or extra output")
	}
	paths, err := filepath.Glob(filepath.Join(temp, "flashclaw-traces", "*", "*", "synthetic-turn-id."+tracing.TurnTraceID(turnCtx)+".jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	body, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	rows := bytes.Split(bytes.TrimSuffix(body, []byte("\n")), []byte("\n"))
	require.Len(t, rows, 5)
	for i, attempt := range attempts {
		var event struct {
			Type       string          `json:"type"`
			Attempt    int             `json:"attempt"`
			SpanID     string          `json:"span_id"`
			Parent     string          `json:"parent_span_id"`
			Input      json.RawMessage `json:"input"`
			Output     json.RawMessage `json:"output"`
			HTTPStatus int             `json:"http_status"`
			Failure    string          `json:"failure_reason"`
		}
		require.NoError(t, json.Unmarshal(rows[i+1], &event))
		assert.Equal(t, "generation.end", event.Type)
		assert.Equal(t, i+1, event.Attempt)
		assert.Equal(t, hex.EncodeToString(attempt.SpanId), event.SpanID)
		assert.Equal(t, hex.EncodeToString(root.SpanId), event.Parent)
		assert.JSONEq(t, sent[i+1], string(event.Input))
		switch i {
		case 0:
			assert.Equal(t, "rate_limited", event.Failure)
			assert.Equal(t, http.StatusTooManyRequests, event.HTTPStatus)
		case 1:
			assert.Contains(t, string(event.Output), "synthetic.txt")
		case 2:
			assert.Contains(t, string(event.Input), "fixture tool result")
		}
	}
	for _, headerOnly := range []string{failedState, turnState, "compaction-routing-token", testRefresh} {
		assert.NotContains(t, string(body), headerOnly)
	}

}

func TestTraceCodexFailedStreams(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		status       int
		want         error
	}{
		{"429", "rate_limited", http.StatusTooManyRequests, ErrRateLimited},
		{"truncated", "sse_unexpected_eof", http.StatusOK, ErrProtocol},
		{"error event", "sse_error_event", http.StatusOK, ErrProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder, sink := tracedContextWithRaw(t, true, tc.status == http.StatusOK)
			p := syntheticCodex(t, false, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Private", "header-only-marker")
				if tc.status != http.StatusOK {
					w.WriteHeader(tc.status)
					if _, err := fmt.Fprintf(w, `{"error":{"message":%q}}`, testAccess); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
					return
				}
				sse(w, map[string]any{"type": "response.created", "response": map[string]any{"model": "partial-model"}})
				for _, chunk := range []string{"partial content ", testAccess[:8], testAccess[8:]} {
					sse(w, map[string]any{"type": "response.output_text.delta", "item_id": "partial-msg", "output_index": 0, "delta": chunk})
				}
				for _, chunk := range []string{`{"path":"partial.txt","credential":`, `"` + testRefresh[:8], testRefresh[8:] + `"}`} {
					sse(w, map[string]any{"type": "response.function_call_arguments.delta", "item_id": "partial-call", "output_index": 1, "delta": chunk})
				}
				if tc.name == "error event" {
					sse(w, map[string]any{"type": "error", "message": "exception Bearer " + testRefresh})
				} else {
					if _, err := fmt.Fprint(w, "data: {\"type\":\"response.reasoning_summary_text.done\",\"item_id\":\"rs\",\"text\":\"partial summary\"}\n"); err != nil {
						t.Errorf("write fixture response: %v", err)
					}
				}
			})
			reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture input"}})
			if !errors.Is(err, tc.want) || reply != "" {
				t.Fatalf("reply = %q, err = %v", reply, err)
			}
			recorder.Close()
			_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
			generation := attempts[0]
			if generation.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR ||
				attr(generation, traceMetadata+"http_status") != strconv.Itoa(tc.status) || attr(generation, traceMetadata+"failure_reason") != tc.reason {
				t.Fatal("failed generation status or failure reason is missing")
			}
			if tc.status == http.StatusOK {
				out := attr(generation, traceOutput)
				wire := string(decodeRawBody(t, attr(generation, traceMetadata+"raw_response_gzip_base64")))
				assert.Contains(t, wire, "data: ")
				assert.Contains(t, wire, testAccess[8:])
				assert.Contains(t, wire, testRefresh[8:])
				assert.NotContains(t, wire, "header-only-marker")
				if !strings.Contains(out, "partial content "+testAccess) || !strings.Contains(out, `\"credential\":\"`+testRefresh+`\"`) || !strings.Contains(out, "partial.txt") || attr(generation, traceModel) != "partial-model" ||
					attr(generation, traceMetadata+"first_event_ms") == "" || attr(generation, traceMetadata+"failure_phase") != "stream" {
					t.Fatal("partial SSE output or timing is missing")
				}
				if tc.name == "truncated" && !strings.Contains(out, "partial summary") {
					t.Fatal("last complete event payload was lost with its delimiter")
				}
			}
		})
	}
}

func TestTraceOpenAIToolRounds(t *testing.T) {
	var baseline []string
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			ctx, recorder, sink := tracedContextWithRaw(t, enabled, !enabled)
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "note.txt"), []byte("fixture file contains "+testSecretKey), 0600))
			var sent, received []string
			client := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				sent = append(sent, string(body))
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+testAPIKey {
					t.Error("incorrect model request")
				}
				w := httptest.NewRecorder()
				switch len(sent) {
				case 1:
					_, _ = fmt.Fprint(w, `{"model":"chat-version","choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"fixture","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"note.txt\"}"}}]},"finish_reason":"tool_calls"}]}`)
				case 2:
					_, _ = fmt.Fprintf(w, `{"model":"chat-version","usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7},"choices":[{"message":{"role":"assistant","content":"fixture chat reply","new_field":%q},"finish_reason":"stop"}]}`, "provider extra "+testAPIKey)
				default:
					_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"fixture chat summary"},"finish_reason":"stop"}]}`)
				}
				_, _ = fmt.Fprint(w, " \r\n")
				received = append(received, w.Body.String())
				return w.Result(), nil
			})}
			p, err := model.NewOpenAI("https://upstream.invalid/v1", "fixture-chat-model", testAPIKey, "synthetic chat prompt", client)
			require.NoError(t, err)
			p.WithTools(tools.New(dir))
			reply, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: "fixture chat question"}})
			if reply != "fixture chat reply" || err != nil {
				t.Fatalf("reply = %q, error = %v", reply, err)
			}
			summary, err := p.Summarize(ctx, `{"turns":[{"user":"synthetic transcript"}]}`)
			if summary != "fixture chat summary" || err != nil || len(sent) != 3 {
				t.Fatalf("summary = %q, error = %v, requests = %d", summary, err, len(sent))
			}
			recorder.Close()
			spans := sink.snapshot()
			if !enabled {
				require.Nil(t, recorder)
				baseline = sent
				require.Len(t, spans, 0, "disabled tracing exported spans")
				return
			}
			if strings.Join(sent, "\n") != strings.Join(baseline, "\n") || len(spans) != 5 {
				t.Fatal("tracing changed model requests or their number")
			}
			_, attempts := traceAttempts(t, spans, "openai.complete", 2)
			_, compact := traceAttempts(t, spans, "openai.summarize", 1)
			for i, span := range append(attempts, compact...) {
				assert.Equal(t, sent[i], attr(span, traceInput))
				assertNoRawBodies(t, span)
				assert.Equal(t, received[i], traceOutputText(t, span))
			}
			if !strings.Contains(attr(attempts[0], traceInput), "synthetic chat prompt") ||
				!strings.Contains(attr(attempts[0], traceOutput), "note.txt") ||
				!strings.Contains(attr(attempts[1], traceInput), "fixture file contains") ||
				!strings.Contains(attr(attempts[1], traceOutput), "provider extra") ||
				attr(attempts[1], traceModel) != "chat-version" || attr(attempts[1], traceUsage) != `{"input":5,"output":2,"total":7}` ||
				!strings.Contains(attr(compact[0], traceInput), "synthetic transcript") || compact[0].Name != "model.compaction" {
				t.Fatal("chat generations did not retain prompts, tool results, output, model, usage or compaction")
			}
		})
	}
}

func TestTraceOpenAIAutomaticCompaction(t *testing.T) {
	ctx, recorder, sink := tracedContext(t, true)
	var summaryCalls int
	httpClient := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var input struct{ Messages []conversation.Message }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			return nil, err
		}
		w := httptest.NewRecorder()
		if input.Messages[0].Content == conversation.CompactionPrompt {
			summaryCalls++
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"automatic summary fixture"},"finish_reason":"stop"}]}`)
		} else {
			if len(input.Messages) != 3 || !strings.Contains(input.Messages[1].Content, "automatic summary fixture") {
				t.Error("final request did not use rebuilt history")
			}
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"automatic reply fixture"},"finish_reason":"stop"}]}`)
		}
		return w.Result(), nil
	})}
	p, err := model.NewOpenAI("https://upstream.invalid", "fixture-model", testAPIKey, "fixture prompt", httpClient)
	require.NoError(t, err)
	key := conversation.Key{ChatID: 42}
	_, channels := storetest.Open(t, t.TempDir())
	history := storetest.Bind(t, channels, storetest.TelegramIdentity(key), key).History
	prior, err := history.BeginTurn(ctx, key, strings.Repeat("雪", 201_000))
	require.NoError(t, err)
	require.NoError(t, history.FinalizeUnfinishedEpochTurn(ctx, key, prior))
	if reply, err := conversation.New(p, history, key).Reply(ctx, "fixture user message"); err != nil || reply != "automatic reply fixture" {
		t.Fatalf("reply = %q, err = %v", reply, err)
	}
	recorder.Close()
	spans := sink.snapshot()
	if summaryCalls != 1 || len(spans) != 3 {
		t.Fatalf("expected one compaction, one answer, and one parent span; got %d compaction calls and %d spans", summaryCalls, len(spans))
	}
	root, attempts := traceAttempts(t, spans, "conversation.reply", 2)
	if attempts[0].Name != "model.compaction" || attempts[1].Name != "model.complete" {
		t.Fatal("expected one compaction Generation followed by a separate normal reply Generation")
	}
	if len(root.Events) != 3 || root.Events[0].Name != "history.begin" || root.Events[1].Name != "history.compaction" ||
		root.Events[2].Name != "history.finish" ||
		!strings.Contains(attr(attempts[1], traceInput), "automatic summary fixture") {
		t.Fatal("compaction and reply persistence were not correlated with rebuilt input")
	}
}

func TestTraceOpenAIPayloadLimit(t *testing.T) {
	ctx, recorder, sink := tracedContext(t, true)
	large := strings.Repeat("z", tracing.PayloadLimit)
	httpClient := &http.Client{Transport: summaryTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		w := httptest.NewRecorder()
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, large)
		return w.Result(), nil
	})}
	p, err := model.NewOpenAI("https://upstream.invalid", "fixture-model", testAPIKey, "fixture prompt", httpClient)
	require.NoError(t, err)
	if _, err := p.Complete(ctx, []conversation.Message{{Role: "user", Content: large}}); err == nil {
		t.Fatal("oversized upstream response should fail")
	}
	recorder.Close()
	traceAttempts(t, sink.snapshot(), "openai.complete", 0)
}

func TestTraceCodexMemorySummary(t *testing.T) {
	ctx, recorder, sink := tracedContext(t, true)
	var sent string
	provider := syntheticCodex(t, false, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model        string            `json:"model"`
			Instructions string            `json:"instructions"`
			Input        json.RawMessage   `json:"input"`
			Reasoning    map[string]string `json:"reasoning"`
			Store        *bool             `json:"store"`
			Stream       bool              `json:"stream"`
		}
		body, readErr := io.ReadAll(r.Body)
		assert.NoError(t, readErr)
		sent = string(body)
		err := json.Unmarshal(body, &req)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/responses" ||
			r.Header.Get("Authorization") != "Bearer "+testAccess || req.Model != "gpt-6.2-astra" ||
			req.Instructions != conversation.MemorySummaryPrompt ||
			!bytes.Contains(req.Input, []byte("daily notes "+testBotToken)) ||
			req.Store == nil || *req.Store || !req.Stream || len(req.Reasoning) != 1 || req.Reasoning["effort"] != "xhigh" {
			t.Errorf("unexpected memory POST or options: %v", err)
		}
		responseEvent(w,
			map[string]any{"type": "reasoning", "id": "r1", "encrypted_content": "opaque-reasoning-fixture"},
			map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{
				{"type": "output_text", "text": "daily summary " + testAccess},
			}},
		)
	})
	summary, err := provider.SummarizeDailyMemory(ctx, "daily notes "+testBotToken, nil)
	if err != nil || summary != "daily summary "+testAccess {
		t.Fatalf("unexpected memory summary: %v", err)
	}
	recorder.Close()
	_, generations := traceAttempts(t, sink.snapshot(), "codex.summarize", 1)
	generation := generations[0]
	assert.Equal(t, sent, attr(generation, traceInput))
	assertNoRawBodies(t, generation)
	if generation.Name != "model.memory.day" || attr(generation, traceMetadata+"http_status") != "200" ||
		attr(generation, traceModel) != "returned-model" ||
		attr(generation, traceParameters) != `{"reasoning.effort":"xhigh","store":false,"stream":true}` ||
		!strings.Contains(attr(generation, traceInput), "daily notes "+testBotToken) ||
		!strings.Contains(attr(generation, traceOutput), "daily summary "+testAccess) ||
		!strings.Contains(attr(generation, traceOutput), `"encrypted_content":"opaque-reasoning-fixture"`) {
		t.Errorf("unexpected Codex memory generation: %v", generation)
	}
}

func TestTraceCodexSSEWireBytes(t *testing.T) {
	const terminal = ": comment  \r\nevent: response.completed\r\n" +
		"data: { \"type\": \"response.completed\",\r\n" +
		`data: "response":{"status":"completed","model":"fixture-sse-model","usage":{"input_tokens":4,"output_tokens":2},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture"}]},{"type":"function_call","call_id":"lookup","name":"read_file","arguments":"{\"path\":\"fixture.txt\"}"}]}}` + "\r\n\r\n"
	for _, tc := range []struct {
		name                             string
		raw, completeBody, oversizedWire bool
	}{
		{"opted in", true, true, false},
		{"opted in with unread tail", true, false, false},
		{"default with unread tail", false, false, false},
		{"default with oversized wire", false, true, true},
		{"opted in with oversized wire", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder, sink := tracedContextWithRaw(t, true, tc.raw)
			wire := terminal
			if tc.oversizedWire {
				wire = strings.Repeat(": fixture comment\r\n", tracing.PayloadLimit/16) + terminal
				require.Greater(t, len(wire), tracing.PayloadLimit)
			}
			p := syntheticCodex(t, false, nil)
			var sent string
			p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				body, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				sent = string(body)
				length := int64(len(wire))
				var stream io.Reader = strings.NewReader(wire)
				if !tc.completeBody {
					length = -1
					stream = io.MultiReader(stream, strings.NewReader(": unread tail\r\n\r\n"))
				}
				return &http.Response{StatusCode: 200, ContentLength: length, Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body: io.NopCloser(stream)}, nil
			})
			ctx, turn := tracing.StartTurn(ctx, "codex.complete", "")
			result, err := p.completeRound(ctx, []byte(`{"fixture":true}`), responseOptions{}, func(completion) error { return nil })
			turn.End(err)
			require.NoError(t, err)
			require.Equal(t, "fixture", result.text)
			calls := result.calls()
			require.Len(t, calls, 1)
			require.Equal(t, "lookup", calls[0].CallID)
			require.Equal(t, "read_file", calls[0].Name)
			require.NotNil(t, calls[0].Arguments)
			require.JSONEq(t, `{"path":"fixture.txt"}`, *calls[0].Arguments)
			recorder.Close()
			if tc.raw && tc.oversizedWire {
				traceAttempts(t, sink.snapshot(), "codex.complete", 0)
				return
			}
			_, span := traceAttempts(t, sink.snapshot(), "codex.complete", 1)
			if tc.raw {
				assertRawRequest(t, span[0], sent)
				require.Equal(t, []byte(wire), decodeRawBody(t, attr(span[0], traceMetadata+"raw_response_gzip_base64")))
			} else {
				require.Equal(t, sent, attr(span[0], traceInput))
				assertNoRawBodies(t, span[0])
			}
			require.JSONEq(t, `{"status":"completed","model":"fixture-sse-model","usage":{"input_tokens":4,"output_tokens":2},"output":[
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture"}]},
				{"type":"function_call","call_id":"lookup","name":"read_file","arguments":"{\"path\":\"fixture.txt\"}"}
			]}`, attr(span[0], traceOutput))
			require.Equal(t, "fixture-sse-model", attr(span[0], traceModel))
			require.JSONEq(t, `{"input":4,"output":2}`, attr(span[0], traceUsage))
			wantLoss := ""
			if !tc.completeBody {
				wantLoss = "body_not_fully_read"
			}
			require.Equal(t, wantLoss, attr(span[0], traceMetadata+"output_loss"))
		})
	}
}

func TestTraceCodexStructuredOutputSizeLimit(t *testing.T) {
	const input = `{"fixture":true}`
	const message = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture answer"}]}`
	payload := strings.Repeat("x", 352<<10)
	response := fmt.Sprintf(`{"status":"completed","output":[%s],"fixture_metadata":%q}`, message, payload)
	terminal := fmt.Sprintf(`{"type":"response.completed","response":%s}`, response)
	item := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"type":"reasoning","fixture_data":%q}`, id, payload)
	}
	first := item("item-a")
	for _, tc := range []struct {
		name, secondID string
		want           int
	}{
		{"fitting preview with repeated item", "item-a", 1},
		{"oversized preview with distinct items", "item-b", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := item(tc.secondID)
			items := []json.RawMessage{[]byte(message), []byte(first)}
			if second != first {
				items = append(items, []byte(second))
			}
			preview, err := json.Marshal(map[string]any{
				"status": "completed", "output": items, "fixture_metadata": payload,
			})
			require.NoError(t, err)
			if tc.want == 0 {
				require.Greater(t, len(preview), tracing.PayloadLimit)
			} else {
				require.LessOrEqual(t, len(preview), tracing.PayloadLimit)
			}

			// Both streams have the same wire size. Only the distinct items
			// both contribute to the assembled Output.
			var wire strings.Builder
			for _, data := range []string{
				fmt.Sprintf(`{"type":"response.output_item.done","item":%s}`, first),
				fmt.Sprintf(`{"type":"response.output_item.done","item":%s}`, second),
				terminal,
			} {
				require.Less(t, len("data: ")+len(data)+1, maxSSEEventBytes)
				fmt.Fprintf(&wire, "data: %s\n\n", data)
			}
			require.Greater(t, wire.Len(), tracing.PayloadLimit)

			ctx, recorder, sink := tracedContext(t, true)
			p := syntheticCodex(t, false, nil)
			p.inference.http.Transport = summaryTransport(func(r *http.Request) (*http.Response, error) {
				_ = r.Body.Close()
				return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(wire.Len()),
					Header: http.Header{"Content-Type": {"text/event-stream"}},
					Body:   io.NopCloser(strings.NewReader(wire.String()))}, nil
			})
			ctx, turn := tracing.StartTurn(ctx, "codex.complete", "")
			result, err := p.completeRound(ctx, []byte(input), responseOptions{}, func(completion) error { return nil })
			turn.End(err)
			require.NoError(t, err)
			require.Equal(t, "fixture answer", result.text)
			recorder.Close()

			_, attempts := traceAttempts(t, sink.snapshot(), "codex.complete", tc.want)
			if tc.want != 0 {
				require.Equal(t, input, attr(attempts[0], traceInput))
				require.Equal(t, string(preview), attr(attempts[0], traceOutput))
				assertNoRawBodies(t, attempts[0])
			}
		})
	}
}

func assertCodexRequestLog(t *testing.T, dir string) {
	t.Helper()
	type row struct {
		Message   string `json:"msg"`
		TurnID    string `json:"turn_id"`
		RequestID string `json:"request_id"`
		Attempt   int    `json:"attempt"`
		Sequence  int    `json:"sequence"`
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	var requests []row
	var sequence int
	for _, path := range paths {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		for line := range bytes.SplitSeq(bytes.TrimSpace(body), []byte("\n")) {
			var entry row
			require.NoError(t, json.Unmarshal(line, &entry))
			if entry.TurnID != "synthetic-turn-id" {
				continue
			}
			switch entry.Message {
			case "model request dispatch":
				switch len(requests) {
				case 1:
					assert.Zero(t, sequence, "rate-limit rejection must precede a stream")
				case 2:
					assert.Positive(t, sequence, "rate-limit retry returned a tool call")
				}
				requests = append(requests, entry)
				sequence = 0
			case "model stream frame":
				require.NotEmpty(t, requests)
				request := requests[len(requests)-1]
				assert.Equal(t, request.RequestID, entry.RequestID)
				assert.Equal(t, request.Attempt, entry.Attempt)
				sequence++
				assert.Equal(t, sequence, entry.Sequence)
			}
		}
	}
	require.Len(t, requests, 3)
	assert.Positive(t, sequence, "tool continuation also streamed")
	assert.NotEmpty(t, requests[0].RequestID)
	assert.NotEmpty(t, requests[2].RequestID)
	assert.Equal(t, requests[0].RequestID, requests[1].RequestID)
	assert.NotEqual(t, requests[0].RequestID, requests[2].RequestID)
	assert.Equal(t, []int{1, 2, 1}, []int{requests[0].Attempt, requests[1].Attempt, requests[2].Attempt})
}
