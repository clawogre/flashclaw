package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/turnprogress"
)

func TestFeishuErrorPostBoundaryUsesSerializedRequest(t *testing.T) {
	const chat, key = "oc_fixture", "om_fixture\x00turn_error"
	const original = " 错误🧪 <at user_id=\"all\"> &\r\n\\n \t "
	plan := func(source string, fits func(string) bool) turnprogress.TurnErrorNotice {
		return turnprogress.PlanTurnError("解释", source, "time", "fixture", "reason", "version", turnErrorPostBytes, fits)
	}
	always := func(string) bool { return true }
	inline := plan(original, always)
	body, err := json.Marshal(createMessageBody(chat, key, "post", plainPost(inline.Text)))
	require.NoError(t, err)
	source := strings.Repeat("x", turnErrorPostBytes-len(body)) + original
	fits := func(text string) bool { return turnErrorPostFits(chat, key, text) }
	boundary := plan(source, fits)
	require.Empty(t, boundary.Attachment)
	body, err = json.Marshal(createMessageBody(chat, key, "post", plainPost(boundary.Text)))
	require.NoError(t, err)
	require.Len(t, body, turnErrorPostBytes)
	require.Equal(t, source+"x", plan(source+"x", fits).Attachment)
}

func TestFeishuProviderOriginalThroughOrdinaryAndTimerTurns(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		timer, long, group           bool
		unconfirmed, revokeAfterFile bool
		interrupted, fortyMB         bool
	}{
		{name: "private ordinary inline"},
		{name: "group ordinary original file", long: true, group: true},
		{name: "group timer inline", timer: true, group: true},
		{name: "private timer original file", timer: true, long: true},
		{name: "group HTTP response interrupted", group: true, long: true, interrupted: true},
		{name: "40 MB above Feishu upload limit", group: true, fortyMB: true},
		{name: "40 MB above Feishu upload limit without length", timer: true, fortyMB: true},
		{name: "file receipt is for another chat", timer: true, long: true, group: true, unconfirmed: true},
		{name: "group revoked during upload", timer: true, long: true, group: true, revokeAfterFile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := fixtureConfig
			cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
			event := fixtureEvent(t)
			if tc.group {
				fixtureGroup(event.Event.Message)
			}
			in, ok := accept(cfg, event)
			require.True(t, ok)
			scope := scopeFor(cfg, in)
			store, channels := storetest.Open(t, t.TempDir())
			original := "  上游: 🧪\r\n第二行 `<at user_id=\"all\"> & ![img](img_fixture)` Authorization: Bearer synthetic\n"
			if tc.long {
				original += strings.Repeat("🧪", 290_000)
			}
			original += "  \t\n "
			if tc.fortyMB {
				const first, last = "  上游错误 🧪\r\n", "\n第二行 \t "
				original = first + strings.Repeat("x", 40_000_000-len(first)-len(last)) + last
			}
			upstream := strings.NewReader(original)
			provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "fixture-only", "Fixture",
				&http.Client{Transport: traceTransport(func(_ *http.Request) (*http.Response, error) {
					resp := fixtureResponse(http.StatusBadGateway, "")
					resp.Body = io.NopCloser(upstream)
					resp.ContentLength = int64(len(original))
					if tc.interrupted {
						resp.ContentLength++
					}
					if tc.fortyMB && tc.timer {
						resp.ContentLength = -1
					}
					return resp, nil
				})})
			require.NoError(t, err)
			fixture := &artifactFixture{uploadBytes: new(bytes.Buffer), answer: func(kind, content string) (int, string, error) {
				if tc.unconfirmed && kind == "file" {
					return http.StatusOK, fmt.Sprintf(`{"code":0,"data":{"message_id":"om_wrong","chat_id":"oc_other","msg_type":"file","body":{"content":%q}}}`, content), nil
				}
				if tc.revokeAfterFile && kind == "upload_file" {
					for n, chat := range cfg.GroupChatIDs {
						if chat == scope.ChatID {
							cfg.GroupChatIDs[n] = "oc_revoked"
						}
					}
				}
				return 0, "", nil
			}}
			api := fixture.client(t, scope.ChatID)
			core, logs := observer.New(zap.DebugLevel)
			b := bot{cfg: cfg, storage: channels, model: provider, artifactAPI: api, logger: zap.New(core),
				telemetry: Telemetry{BuildVersion: "fixture-version"},
				notice: func(ctx context.Context, in incoming, content string) error {
					return sendNoticePost(ctx, api, in, content)
				},
				timerPost: func(ctx context.Context, chat, key, content string) error {
					return createPost(ctx, api, chat, key, content)
				},
			}
			if tc.timer {
				mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
				fireHandoffFixture(t, store, mapping)
				b.timerTurn(ctx, tickerWake{mapping: mapping})
			} else {
				b.turn(ctx, in)
			}
			want := []string{"post"}
			if tc.long && !tc.interrupted {
				want = []string{"upload_file", "file", "post"}
				require.Equal(t, []string{turnprogress.TurnErrorFilename}, fixture.fileNames)
				require.Equal(t, []byte(original), fixture.uploadBytes.Bytes())
			}
			if tc.revokeAfterFile {
				require.Equal(t, []string{"upload_file"}, fixture.kinds())
				return
			}
			require.Equal(t, want, fixture.kinds())
			nodes, err := decodePostNodes(fixture.calls[len(fixture.calls)-1].content)
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			require.Equal(t, "text", nodes[0].Tag)
			notice := nodes[0].Text
			require.Contains(t, notice, "FlashClaw：fixture-version")
			if !tc.interrupted && !tc.fortyMB {
				require.NotContains(t, notice, "model HTTP status 502")
			}
			switch {
			case tc.fortyMB:
				require.Contains(t, notice, "超出本渠道可发送的原文大小上限")
				require.NotContains(t, notice, "上游错误 🧪")
				require.NotContains(t, notice, "原始错误见附件")
				require.Empty(t, fixture.uploadBytes.Bytes())
				if tc.timer {
					require.Equal(t, maxArtifactFile+1, len(original)-upstream.Len())
				} else {
					require.Less(t, len(original)-upstream.Len(), maxArtifactFile)
				}
			case tc.interrupted:
				require.Contains(t, notice, "未能取得完整原始错误（读取中断）")
				require.NotContains(t, notice, "Authorization: Bearer synthetic")
			case tc.long:
				require.NotContains(t, notice, "Authorization: Bearer synthetic")
				if tc.unconfirmed {
					require.Contains(t, notice, "未能确认原始错误附件已送达")
					require.NotContains(t, notice, "原始错误见附件")
				} else {
					require.Contains(t, notice, "原始错误见附件："+turnprogress.TurnErrorFilename)
				}
			default:
				require.Contains(t, notice, "原始错误：\n"+original+"\n\n发生时间：")
			}
			for _, entry := range logs.All() {
				require.NotContains(t, fmt.Sprint(entry.ContextMap()), "Authorization: Bearer synthetic")
			}
		})
	}
}

func TestFeishuLocalModelErrorThroughOrdinaryAndTimerNotices(t *testing.T) {
	const source = "  unknown fixture 🧪\r\n第二行 \t "
	for _, timer := range []bool{false, true} {
		t.Run(fmt.Sprintf("timer=%t", timer), func(t *testing.T) {
			ctx := t.Context()
			_, channels := storetest.Open(t, t.TempDir())
			in := incoming{id: "om_fixture", chat: "oc_private"}
			scope := scopeFor(fixtureConfig, in)
			bound := bindFeishuFixture(t, channels, scope)
			var posts []string
			b := bot{cfg: fixtureConfig, scoped: bound, logger: zap.NewNop(),
				notice: func(_ context.Context, original incoming, content string) error {
					assert.Equal(t, in.chat, original.chat)
					posts = append(posts, content)
					return nil
				},
				timerPost: func(_ context.Context, chat, _, content string) error {
					assert.Equal(t, scope.ChatID, chat)
					posts = append(posts, content)
					return nil
				},
			}
			failure := errors.New(source)
			if timer {
				b.reportTimerFailure(ctx, feishuMapping{Key: bound.Key, Scope: scope}, 1, failure, "turn-fixture")
			} else {
				b.reportModelFailure(ctx, in, bound.Key, scope, failure, "turn-fixture")
			}
			require.Len(t, posts, 1)
			nodes, err := decodePostNodes(posts[0])
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			assert.Contains(t, nodes[0].Text, "本地错误：\n"+source+"\n\n发生时间：")
			assert.NotContains(t, nodes[0].Text, "原始错误：")
		})
	}
}

func TestFeishuTransportCancellationThroughOrdinaryAndTimerTurns(t *testing.T) {
	const private = "fixture-private-transport-credential"
	for _, route := range []string{"ordinary", "timer"} {
		for _, tc := range []struct {
			name string
			stop error
		}{
			{name: "live caller"},
			{name: "canceled caller", stop: context.Canceled},
			{name: "service shutdown", stop: conversation.ErrShutdown},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				ctx, stop := context.WithCancelCause(t.Context())
				defer stop(nil)
				store, channels := storetest.Open(t, t.TempDir())
				event := fixtureEvent(t)
				if route == "timer" {
					fixtureGroup(event.Event.Message)
				}
				in, ok := accept(fixtureConfig, event)
				require.True(t, ok)
				scope := scopeFor(fixtureConfig, in)
				var dispatched int
				var posts []string
				b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
					model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
						encode := func() ([]byte, error) { return json.Marshal(messages) }
						_, err := conversation.PrepareModelRequestWithMessages(ctx, func() int { return 1 << 20 }, func(batch []conversation.Message) error {
							messages = append(messages, batch...)
							return nil
						}, encode, encode)
						if err != nil {
							return "", err
						}
						request, release, err := conversation.DispatchModelRequest(ctx)
						if err != nil {
							return "", err
						}
						defer release()
						dispatched++
						assert.NoError(t, request.Err())
						diagnostic := model.BeginInferenceDiagnostic()
						failure := diagnostic.Wrap(ctx, fmt.Errorf("%s: %w", private, context.Canceled))
						assert.ErrorIs(t, failure, context.Canceled)
						if tc.stop != nil {
							// A caller or shutdown cancellation takes precedence even
							// after a transport interruption has already been observed.
							stop(tc.stop)
						}
						return "", failure
					}),
					reply: func(context.Context, incoming, string) error {
						t.Error("a failed turn delivered an ordinary reply")
						return nil
					},
					notice: func(request context.Context, target incoming, content string) error {
						assert.Equal(t, "ordinary", route)
						assert.NoError(t, request.Err())
						assert.Equal(t, in.chat, target.chat)
						assert.Equal(t, in.id, target.id)
						posts = append(posts, content)
						return nil
					},
					timerPost: func(request context.Context, chat, key, content string) error {
						assert.Equal(t, "timer", route)
						assert.NoError(t, request.Err())
						assert.Equal(t, scope.ChatID, chat)
						assert.True(t, strings.HasSuffix(key, "\x00turn_error"))
						posts = append(posts, content)
						return nil
					},
				}
				if route == "timer" {
					mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
					fireHandoffFixture(t, store, mapping)
					b.timerTurn(ctx, tickerWake{mapping: mapping})
				} else {
					b.turn(ctx, in)
				}
				require.Equal(t, 1, dispatched)
				if tc.stop != nil {
					assert.Empty(t, posts)
					return
				}
				require.Len(t, posts, 1)
				text := debugPostText(t, posts[0])
				assert.Contains(t, text, "未收到 HTTP 响应：请求阶段中断")
				assert.NotContains(t, text, private)
				assert.NotContains(t, text, "原始错误：")
			})
		}
	}
}

func TestFeishuFinalPostRetryDoesNotReuseExpiredCredentialResponse(t *testing.T) {
	const firstBody = `{"code":99991663,"msg":"expired first credential fixture"}`
	const chat = "oc_retry_receipt"
	var posts int
	transport := imageTestTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
		case "/open-apis/im/v1/messages":
			posts++
			if posts == 1 {
				resp := tickerFixtureResponse(firstBody)
				resp.StatusCode = http.StatusUnauthorized
				return resp, nil
			}
			return nil, context.DeadlineExceeded
		default:
			return nil, fmt.Errorf("unexpected fixture path: %s", req.URL.Path)
		}
	})
	api := lark.NewClient("cli_final_post_retry_fixture", "synthetic",
		lark.WithOpenBaseUrl("https://retry.test.invalid"), lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(newImageBoundHTTPClient(transport)))
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	ctx := servicelog.WithLogger(context.WithValue(t.Context(), finalPostReceiptKey{}, true), logger)
	err := createPost(ctx, api, chat, "retry-fixture", richText("fixture final"))
	require.Equal(t, 2, posts)
	var failure *turnprogress.ReplyDeliveryError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, "unconfirmed", failure.Outcome)
	assert.Empty(t, failure.Original)
	receipts := logs.FilterMessage("Feishu post delivery").FilterField(zap.String("outcome", "unconfirmed")).All()
	require.Len(t, receipts, 1)
	assert.EqualValues(t, 0, receipts[0].ContextMap()["http_status"])
	var notice string
	b := bot{logger: logger}
	b.reportReplyDeliveryFailure(ctx, chat, "notice", "turn-fixture", err, func(context.Context) bool { return true },
		func(_ context.Context, post string) error { notice = post; return nil })
	assert.Contains(t, notice, "飞书未确认正文送达")
	assert.NotContains(t, notice, "expired first credential fixture")
}

func TestFeishuFinalPostRequiresExplicitSuccessCode(t *testing.T) {
	const data = `"data":{"message_id":"om_fixture","chat_id":"oc_private","body":{"content":"private message receipt fixture"}}`
	for _, tc := range []struct {
		name, prefix, reason string
		status               int
	}{
		{name: "missing code", status: 200, reason: "missing_success_code"},
		{name: "null code", status: 200, prefix: `"code":null,`, reason: "missing_success_code"},
		{name: "explicit zero", status: 200, prefix: `"code":0,`},
		{name: "success-shaped gateway receipt", status: 502, prefix: `"code":0,`, reason: "receipt_unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := incoming{chat: "oc_private"}
			fixture := &artifactFixture{answer: func(_, _ string) (int, string, error) {
				return tc.status, "{" + tc.prefix + data + "}", nil
			}}
			api := fixture.client(t, in.chat)
			core, logs := observer.New(zap.DebugLevel)
			ctx := servicelog.WithLogger(t.Context(), zap.New(core))
			strict := context.WithValue(ctx, finalPostReceiptKey{}, true)
			err := createPost(strict, api, in.chat, "formal-fixture", richText("test answer"))
			if tc.reason == "" {
				require.NoError(t, err)
				assert.Equal(t, 1, logs.FilterField(zap.String("outcome", "acknowledged")).Len())
			} else {
				var failure *turnprogress.ReplyDeliveryError
				require.ErrorAs(t, err, &failure)
				assert.Equal(t, "unconfirmed", failure.Outcome)
				assert.Empty(t, failure.Original)
				assert.Equal(t, 1, logs.FilterField(zap.String("reason", tc.reason)).Len())
			}
			if tc.status == 200 {
				require.NoError(t, createPost(ctx, api, in.chat, "ordinary-fixture", richText("test notice")))
				require.Equal(t, []string{"post", "post"}, fixture.kinds())
			} else {
				require.Equal(t, []string{"post"}, fixture.kinds())
			}
		})
	}
}

func TestFeishuFinalPostBoundsGatewayTimeoutReceipt(t *testing.T) {
	const exact = " gateway timeout fixture\n "
	for _, tc := range []struct {
		name       string
		body       string
		readErr    error
		artifact   bool
		wantRead   int
		wantOrigin string
	}{
		{name: "small", body: exact, wantRead: len(exact), wantOrigin: exact},
		{name: "oversized", body: exact + strings.Repeat("x", 2*maxMessageBody), wantRead: maxMessageBody + 1},
		{name: "oversized combined post", body: exact + strings.Repeat("x", 2*maxMessageBody), artifact: true, wantRead: maxMessageBody + 1},
		{name: "body deadline", body: exact, readErr: context.DeadlineExceeded, wantRead: len(exact)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chat = "oc_gateway_timeout"
			responseBody := &feishuCountedReceipt{reader: strings.NewReader(tc.body)}
			if tc.readErr != nil {
				responseBody.reader = io.MultiReader(responseBody.reader, iotest.ErrReader(tc.readErr))
			}
			var posts int
			transport := imageTestTransport(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/open-apis/auth/v3/tenant_access_token/internal":
					return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
				case "/open-apis/im/v1/messages":
					posts++
					_, ok := req.Context().Deadline()
					assert.True(t, ok, "gateway receipt must use the HTTP request deadline")
					return &http.Response{StatusCode: http.StatusGatewayTimeout, ContentLength: -1, Body: responseBody}, nil
				default:
					return nil, fmt.Errorf("unexpected fixture path: %s", req.URL.Path)
				}
			})
			api := lark.NewClient("cli_final_post_504_fixture", "synthetic",
				lark.WithOpenBaseUrl("https://gateway.test.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(newImageBoundHTTPClient(transport)))
			ctx := context.WithValue(t.Context(), finalPostReceiptKey{}, true)
			var err error
			if tc.artifact {
				_, err = publishArtifact(ctx, api, zap.NewNop(), chat, "gateway-fixture", "post", richText("combined answer"), "")
			} else {
				err = createPost(ctx, api, chat, "gateway-fixture", richText("test answer"))
			}
			var failure *turnprogress.ReplyDeliveryError
			require.ErrorAs(t, err, &failure)
			assert.Equal(t, "unconfirmed", failure.Outcome)
			assert.Equal(t, tc.wantOrigin, failure.Original)
			assert.Equal(t, tc.wantRead, responseBody.read)
			assert.True(t, responseBody.closed)
			assert.Equal(t, 1, posts)
			var notices []string
			b := bot{logger: zap.NewNop()}
			b.reportReplyDeliveryFailure(ctx, chat, "notice", "turn-fixture", err, func(context.Context) bool { return true },
				func(_ context.Context, post string) error { notices = append(notices, post); return nil })
			require.Len(t, notices, 1)
			nodes, err := decodePostNodes(notices[0])
			require.NoError(t, err)
			require.Len(t, nodes, 1)
			assert.Contains(t, nodes[0].Text, "飞书未确认正文送达")
			if tc.wantOrigin != "" {
				assert.Contains(t, nodes[0].Text, "原始错误：\n"+exact+"\n\n发生时间：")
			} else {
				assert.NotContains(t, nodes[0].Text, "gateway timeout fixture")
			}
		})
	}
}

type feishuCountedReceipt struct {
	reader io.Reader
	read   int
	closed bool
}

func (r *feishuCountedReceipt) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += n
	return n, err
}

func (r *feishuCountedReceipt) Close() error {
	r.closed = true
	return nil
}
