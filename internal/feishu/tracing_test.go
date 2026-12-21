package feishu

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tracing"
)

type traceTransport func(*http.Request) (*http.Response, error)

func (f traceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func traceFixture(t *testing.T, content, raw bool, outputs ...string) (*tracing.Recorder, func() []*tracepb.Span) {
	t.Helper()
	var mu sync.Mutex
	var spans []*tracepb.Span
	recorder, err := tracing.New(config.Tracing{
		CaptureContent: content, CaptureRawBodies: raw, Outputs: outputs, PublicKey: "fixture-public", SecretKey: "fixture-secret",
		Endpoint: "https://traces.example.invalid/api/public/otel/v1/traces",
	}, t.TempDir(), zap.NewNop(), &http.Client{Transport: traceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		packet, err := io.ReadAll(gz)
		if err != nil {
			return nil, err
		}
		var request collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(packet, &request); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, resource := range request.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				spans = append(spans, scope.Spans...)
			}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})})
	require.NoError(t, err)
	closeRecorder := sync.OnceFunc(recorder.Close)
	t.Cleanup(closeRecorder)
	return recorder, func() []*tracepb.Span {
		closeRecorder()
		mu.Lock()
		defer mu.Unlock()
		return append([]*tracepb.Span(nil), spans...)
	}
}

func spanFields(span *tracepb.Span) map[string]string {
	fields := make(map[string]string, len(span.Attributes))
	for _, field := range span.Attributes {
		fields[field.Key] = field.Value.GetStringValue()
	}
	return fields
}

func fixtureResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": {"application/json"}}}
}

func TestFeishuTurnTracing(t *testing.T) {
	type foreignKey struct{}
	responses := []string{
		`{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}],"fixture_media":"data:image/png;base64,AA=="}`,
	}
	const turnField = "langfuse.observation.metadata.turn_id"
	for _, tc := range []struct {
		name                string
		content, raw, mixed bool
	}{
		{name: "Feishu only", content: true},
		{name: "mixed with raw bodies", content: true, raw: true, mixed: true},
		{name: "disabled even with raw configured", raw: true, mixed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, finish := traceFixture(t, tc.content, tc.raw)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			parent := context.WithValue(ctx, foreignKey{}, "foreign-value")
			var telegram *tracing.Turn
			if tc.mixed {
				foreign := recorder
				if foreign == nil {
					foreign, _ = traceFixture(t, true, false)
				}
				parent, telegram = tracing.StartTurn(foreign.Context(parent), "telegram.turn", "telegram-fixture")
				require.NotEmpty(t, tracing.TurnTraceID(parent))
			}
			var sent [][]byte
			backend, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "fixture-model-key", "fixture system prompt",
				&http.Client{Transport: traceTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					body, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if len(sent) >= len(responses) {
						return nil, fmt.Errorf("unexpected inference request")
					}
					response := responses[len(sent)]
					sent = append(sent, body)
					assert.Equal(t, "Bearer fixture-model-key", req.Header.Get("Authorization"))
					return fixtureResponse(http.StatusOK, response), nil
				})})
			require.NoError(t, err)
			core, logs := observer.New(zap.InfoLevel)
			b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.New(core),
				telemetry: Telemetry{Recorder: recorder, BuildVersion: "dev"},
				model: modelFunc(func(modelCtx context.Context, messages []conversation.Message) (string, error) {
					assert.Equal(t, tc.content, tracing.Enabled(modelCtx))
					assert.Nil(t, modelCtx.Value(foreignKey{}))
					assert.Equal(t, ctx.Done(), modelCtx.Done())
					deadline, _ := ctx.Deadline()
					got, ok := modelCtx.Deadline()
					assert.True(t, ok)
					assert.Equal(t, deadline, got)
					return backend.Complete(modelCtx, messages)
				}),
				reply: func(_ context.Context, _ incoming, content string) error {
					assert.Contains(t, content, "fixture answer")
					return nil
				},
			}
			for _, group := range []bool{false, true} {
				event := fixtureEvent(t)
				if group {
					fixtureGroup(event.Event.Message)
				}
				in, ok := accept(b.cfg, event)
				require.True(t, ok)
				b.turn(parent, in)
			}
			q := newInbox(parent, b.cfg, b.turn)
			t.Cleanup(q.close)
			for _, group := range []bool{false, true} {
				unauthorized := fixtureEvent(t)
				if group {
					fixtureGroup(unauthorized.Event.Message)
					unauthorized.Event.Message.ChatId = new("oc_unlisted")
				} else {
					unauthorized.Event.Sender.SenderId.OpenId = new("ou_other")
				}
				require.NoError(t, b.receiver(q)(parent, unauthorized))
			}
			q.close()
			require.Empty(t, q.seen)
			require.Len(t, sent, 2)
			entries := logs.FilterMessage("Feishu reply workflow completed").All()
			require.Len(t, entries, 2)
			first, ok := entries[0].ContextMap()["turn_id"].(string)
			require.True(t, ok)
			second, ok := entries[1].ContextMap()["turn_id"].(string)
			require.True(t, ok)
			assert.NotEmpty(t, first)
			assert.NotEmpty(t, second)
			assert.NotEqual(t, first, second)

			telegram.End(nil)
			spans := finish()
			if !tc.content {
				require.Empty(t, spans)
				return
			}
			want := 4
			if tc.mixed {
				want++
			}
			require.Len(t, spans, want)
			roots := map[string]*tracepb.Span{}
			for _, span := range spans {
				assert.NotContains(t, span.String(), "fixture-model-key")
				assert.NotContains(t, span.String(), "oc_private")
				assert.NotContains(t, span.String(), "oc_group")
				assert.NotContains(t, span.String(), "ou_actor")
				assert.NotContains(t, span.String(), "om_first")
				assert.NotContains(t, span.String(), "delivery1")
				if span.Name == "feishu.turn" || span.Name == "telegram.turn" {
					assert.Empty(t, span.ParentSpanId)
					roots[spanFields(span)[turnField]] = span
				}
			}
			f := roots[first]
			s := roots[second]
			require.NotNil(t, f)
			require.NotNil(t, s)
			assert.NotEqual(t, f.TraceId, s.TraceId)
			if tc.mixed {
				peer := roots["telegram-fixture"]
				require.NotNil(t, peer)
				assert.NotEqual(t, peer.TraceId, f.TraceId)
				assert.NotEqual(t, peer.TraceId, s.TraceId)
			}
			for i, id := range []string{first, second} {
				count := 0
				for _, span := range spans {
					fields := spanFields(span)
					if span.Name != "model.complete" || fields[turnField] != id {
						continue
					}
					count++
					assert.Equal(t, roots[id].TraceId, span.TraceId)
					assert.Equal(t, roots[id].SpanId, span.ParentSpanId)
					assert.Equal(t, string(sent[i]), fields["langfuse.observation.input"])
					var output string
					require.NoError(t, json.Unmarshal([]byte(fields["langfuse.observation.output"]), &output))
					assert.Equal(t, responses[i], output)
					raw, present := fields["langfuse.observation.metadata.raw_request_gzip_base64"]
					assert.Equal(t, tc.raw, present)
					rawResponse, responsePresent := fields["langfuse.observation.metadata.raw_response_gzip_base64"]
					// The provider keeps ordinary JSON in Output and adds raw
					// response bytes for JSON that contains an image data URL.
					assert.Equal(t, tc.raw && strings.Contains(responses[i], "data:image/"), responsePresent)
					if present {
						assert.Equal(t, sent[i], decodeFixtureWire(t, raw))
					}
					if responsePresent {
						assert.Equal(t, responses[i], string(decodeFixtureWire(t, rawResponse)))
					}
				}
				assert.Equal(t, 1, count)
			}
		})
	}
}

func decodeFixtureWire(t *testing.T, body string) []byte {
	t.Helper()
	zipped, err := base64.StdEncoding.DecodeString(body)
	require.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(zipped))
	require.NoError(t, err)
	wire, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return wire
}

func TestFeishuFailureCorrelation(t *testing.T) {
	const (
		build   = "v0.0.0-fixture"
		key     = "fixture-private-model-api-key"
		token   = "fixture-private-feishu-token"
		header  = "fixture-private-header"
		request = "fixture-private-request-text"
		body    = "fixture-private-response-text"
	)
	secrets := []string{key, token, header, request, body, fixtureConfig.AppSecret}
	for i, tc := range []struct {
		name, reason, final string
		modelError          bool
		transportError      bool
		finalStatus         int
		noticeUnconfirmed   bool
		disabled            bool
	}{
		{name: "model failure", reason: "model_error", modelError: true},
		{name: "230001 without receipt over HTTP 400", reason: "final_send_rejected", finalStatus: http.StatusBadRequest, final: `{"code":230001,"msg":"` + body + `"}`},
		{name: "230001 without receipt over HTTP 200", reason: "final_send_rejected", final: `{"code":230001,"msg":"` + body + `"}`},
		{name: "ambiguous final failure", reason: "final_send_unconfirmed", transportError: true},
		{name: "missing final receipt", reason: "final_send_unconfirmed", final: `{"code":0,"msg":"` + body + `"}`},
		{name: "malformed final response", reason: "final_send_unconfirmed", final: body},
		{name: "receipt with error code", reason: "final_send_unconfirmed", final: `{"code":230001,"data":{"message_id":"om_maybe"}}`},
		{name: "receipt with non-success HTTP status", reason: "final_send_unconfirmed", finalStatus: http.StatusBadRequest, final: `{"code":0,"data":{"message_id":"om_maybe"}}`},
		{name: "model failure without tracing", reason: "model_error", modelError: true, disabled: true},
		{name: "missing notice receipt", reason: "model_error", modelError: true, noticeUnconfirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, finish := traceFixture(t, !tc.disabled, false)
			core, logs := observer.New(zap.InfoLevel)
			type post struct {
				ReceiveID string `json:"receive_id"`
				Type      string `json:"msg_type"`
				UUID      string `json:"uuid"`
				Content   string `json:"content"`
			}
			var posts []post
			api := lark.NewClient(fmt.Sprintf("cli_diagnosticfixture%d", i), fixtureConfig.AppSecret,
				lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return fixtureResponse(http.StatusOK, `{"code":0,"tenant_access_token":"`+token+`","expire":7200}`), nil
					}
					assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
					assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
					var p post
					if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
						return nil, err
					}
					posts = append(posts, p)
					if !tc.modelError && len(posts) == 1 {
						if tc.transportError {
							return nil, fmt.Errorf("send transport: %w", fmt.Errorf("%s", strings.Join(secrets, " ")))
						}
						status := tc.finalStatus
						if status == 0 {
							status = http.StatusOK
						}
						response := fixtureResponse(status, tc.final)
						response.Header.Set("X-Private-Fixture", header)
						return response, nil
					}
					if tc.noticeUnconfirmed {
						return fixtureResponse(http.StatusOK, `{"code":0}`), nil
					}
					return fixtureResponse(http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"message_id":"om_notice","chat_id":%q}}`, p.ReceiveID)), nil
				})))
			modelCalls := 0
			backend, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", key, "fixture prompt",
				&http.Client{Transport: traceTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					assert.Equal(t, "Bearer "+key, req.Header.Get("Authorization"))
					if tc.modelError {
						return fixtureResponse(http.StatusServiceUnavailable, `{"error":{"message":"`+body+`"}}`), nil
					}
					return fixtureResponse(http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":"fixture answer"}}]}`), nil
				})})
			require.NoError(t, err)
			b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.New(core), telemetry: Telemetry{Recorder: recorder, BuildVersion: build},
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					modelCalls++
					answer, err := backend.Complete(ctx, messages)
					if err != nil {
						return "", fmt.Errorf("%s: %w", strings.Join(secrets, " "), err)
					}
					return answer, nil
				}),
				reply: func(ctx context.Context, in incoming, content string) error {
					return sendPost(ctx, api, in, content)
				},
				notice: func(ctx context.Context, in incoming, content string) error {
					return sendNoticePost(ctx, api, in, content)
				},
			}
			event := fixtureEvent(t)
			fixtureGroup(event.Event.Message)
			in, ok := accept(fixtureConfig, event)
			require.True(t, ok)
			in.text = request
			q := newInbox(t.Context(), b.cfg, b.turn)
			defer q.close()
			require.NoError(t, q.submit(t.Context(), in))
			q.workers.Wait()
			require.NoError(t, q.submit(t.Context(), in))
			q.workers.Wait()
			assert.Equal(t, 1, modelCalls, "completed admissions suppress in-process replay")
			if tc.modelError {
				require.Len(t, posts, 1)
			} else {
				require.Len(t, posts, 2, "one answer attempt and one error notice")
				assert.Equal(t, in.chat, posts[1].ReceiveID)
				assert.NotEqual(t, posts[0].UUID, posts[1].UUID)
				assert.Contains(t, posts[1].Content, "FlashClaw 未完成本轮")
				if tc.reason == "final_send_rejected" {
					assert.Contains(t, posts[1].Content, body)
				}
			}
			assert.Equal(t, in.chat, posts[0].ReceiveID)
			assert.Equal(t, "post", posts[0].Type)
			assert.NotEmpty(t, posts[0].UUID)
			if !tc.modelError {
				assert.Contains(t, posts[0].Content, "fixture answer")
			}

			entries := logs.All()
			wantLogs := 1
			if tc.noticeUnconfirmed {
				wantLogs++
			}
			require.Len(t, entries, wantLogs)
			fields := entries[0].ContextMap()
			id, ok := fields["turn_id"].(string)
			require.True(t, ok)
			require.NotEmpty(t, id)
			assert.Equal(t, build, fields["version"])
			assert.Equal(t, tc.reason, fields["reason"])
			timestamp, ok := fields["occurred_at"].(string)
			require.True(t, ok)
			_, err = time.Parse(time.RFC3339, timestamp)
			require.NoError(t, err)
			if tc.noticeUnconfirmed {
				assert.Equal(t, id, entries[1].ContextMap()["turn_id"])
				assert.Equal(t, "notice_send_failed", entries[1].ContextMap()["reason"])
			}
			if tc.modelError {
				var notice struct {
					Zh struct {
						Content [][]struct{ Tag, Text string }
					} `json:"zh_cn"`
				}
				require.NoError(t, json.Unmarshal([]byte(posts[0].Content), &notice))
				require.Len(t, notice.Zh.Content, 1)
				require.Len(t, notice.Zh.Content[0], 1)
				node := notice.Zh.Content[0][0]
				assert.Equal(t, "text", node.Tag)
				assert.Contains(t, node.Text, "⚠️ FlashClaw 未完成本轮")
				assert.Contains(t, node.Text, "排障编号："+id+" · "+tc.reason)
				assert.Contains(t, node.Text, "发生时间："+timestamp)
				assert.Contains(t, node.Text, "FlashClaw："+build)
			}
			spans := finish()
			if tc.disabled {
				require.Empty(t, spans)
			} else {
				require.Len(t, spans, 2)
			}
			var root *tracepb.Span
			for _, span := range spans {
				assert.Equal(t, id, spanFields(span)["langfuse.observation.metadata.turn_id"])
				if span.Name == "feishu.turn" {
					root = span
					assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, span.Status.GetCode())
					assert.Equal(t, "request_failed", span.Status.GetMessage())
					for _, secret := range secrets {
						assert.NotContains(t, span.String(), secret)
					}
				}
			}
			if !tc.disabled {
				require.NotNil(t, root)
			}
			for _, secret := range secrets {
				for _, entry := range entries {
					assert.NotContains(t, fmt.Sprint(entry.ContextMap()), secret)
				}
				for _, p := range posts {
					if (tc.modelError || tc.reason == "final_send_rejected" && p.UUID == posts[1].UUID) && secret == body {
						// This upstream fixture belongs in the authorized notice,
						// but never in the turn log or trace.
						assert.Contains(t, p.Content, body)
						continue
					}
					assert.NotContains(t, p.Content, secret)
				}
			}
		})
	}
}

func TestFeishuCanceledTurnSkipsFailureNotice(t *testing.T) {
	recorder, finish := traceFixture(t, true, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	core, logs := observer.New(zap.InfoLevel)
	b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.New(core),
		telemetry: Telemetry{Recorder: recorder, BuildVersion: "dev"},
		model: modelFunc(func(modelCtx context.Context, _ []conversation.Message) (string, error) {
			cancel()
			require.ErrorIs(t, modelCtx.Err(), context.Canceled)
			return "", modelCtx.Err()
		}),
		reply: func(context.Context, incoming, string) error {
			t.Error("canceled turn attempted a final reply")
			return nil
		},
		notice: func(context.Context, incoming, string) error {
			t.Error("canceled turn attempted a notice")
			return nil
		},
	}
	in, ok := accept(b.cfg, fixtureEvent(t))
	require.True(t, ok)
	b.turn(ctx, in)
	entries := logs.FilterMessage("Feishu turn failed").All()
	require.Len(t, entries, 1)
	assert.Equal(t, "canceled", entries[0].ContextMap()["reason"])
	spans := finish()
	require.Len(t, spans, 1)
	assert.Equal(t, entries[0].ContextMap()["turn_id"], spanFields(spans[0])["langfuse.observation.metadata.turn_id"])
}

func TestFeishuTurnDoesNotExportInheritedTrace(t *testing.T) {
	parent := t.TempDir()
	var packets [][]byte
	recorder, err := tracing.New(config.Tracing{
		CaptureContent: true, PublicKey: "fixture-public", SecretKey: "fixture-secret",
		Endpoint: "https://traces.example.invalid/api/public/otel/v1/traces",
	}, parent, zap.NewNop(), &http.Client{Transport: traceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		gz, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		packet, err := io.ReadAll(gz)
		if err != nil {
			return nil, err
		}
		packets = append(packets, packet)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})})
	require.NoError(t, err)
	t.Cleanup(recorder.Close)

	ctx, cancel := context.WithTimeout(recorder.Context(t.Context()), time.Minute)
	defer cancel()
	telegramCtx, telegramTurn := tracing.StartTurn(ctx, "telegram-fixture", "")
	require.NotNil(t, telegramTurn)
	telegramTraceID := tracing.TurnTraceID(telegramCtx)
	require.NotEmpty(t, telegramTraceID)

	calls := 0
	b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(),
		loadMemory: func(context.Context) string { return "feishu-private-shared-fixture" },
		model: modelFunc(func(modelCtx context.Context, messages []conversation.Message) (string, error) {
			calls++
			require.Len(t, messages, 2*calls)
			assert.Contains(t, messages[0].Content, "feishu-private-shared-fixture")
			assert.False(t, tracing.Enabled(modelCtx))
			assert.Empty(t, tracing.TurnTraceID(modelCtx))
			deadline, ok := modelCtx.Deadline()
			want, _ := ctx.Deadline()
			assert.True(t, ok)
			assert.Equal(t, want, deadline)
			assert.Equal(t, ctx.Done(), modelCtx.Done())
			g := tracing.StartGeneration(modelCtx, "fixture", "inference", "fake", []byte(`{"input":"feishu-private-prompt-history"}`))
			assert.Nil(t, g)
			if g != nil {
				g.StreamOutput([]byte(`{"output":"feishu-private-reply"}`))
				g.End("", "")
			}
			return "feishu-private-reply", nil
		}),
		reply: func(replyCtx context.Context, _ incoming, _ string) error {
			assert.False(t, tracing.Enabled(replyCtx))
			assert.Empty(t, tracing.TurnTraceID(replyCtx))
			return nil
		},
	}
	b.turn(telegramCtx, incoming{chat: "oc_private", privateAuthorized: true, id: "om_traceone", text: "feishu-private-history"})
	b.turn(telegramCtx, incoming{chat: "oc_private", privateAuthorized: true, id: "om_tracetwo", text: "feishu-private-prompt"})
	require.Equal(t, 2, calls)
	assert.True(t, tracing.Enabled(telegramCtx))
	assert.Equal(t, telegramTraceID, tracing.TurnTraceID(telegramCtx))
	g := tracing.StartGeneration(telegramCtx, "fixture", "inference", "fake", []byte(`{"input":"telegram-public-fixture"}`))
	require.NotNil(t, g)
	g.End("", "")
	telegramTurn.End(nil)
	recorder.Close()
	require.Len(t, packets, 2) // The Telegram root and generation.
	for _, packet := range packets {
		assert.NotContains(t, string(packet), "feishu-private-")
	}
}

func TestTurnOverviewExcludesCommentary(t *testing.T) {
	r, finish := traceFixture(t, true, false, "otlp")
	b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.NewNop(), telemetry: Telemetry{Recorder: r}, model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
		return conversation.FilterFinalReplyParts(ctx, "Checking. ", "Friday."), nil
	}), reply: func(_ context.Context, _ incoming, content string) error {
		assert.Contains(t, content, "Checking.")
		assert.Contains(t, content, "Friday.")
		return nil
	}}
	in, ok := accept(b.cfg, fixtureEvent(t))
	require.True(t, ok)
	b.turn(t.Context(), in)
	spans := finish()
	require.Len(t, spans, 1)
	require.Equal(t, "Friday.", spanFields(spans[0])["output.value"])
}
