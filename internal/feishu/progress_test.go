package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

func TestProgressCardsStayWithTheirTurns(t *testing.T) {
	type patch struct{ id, status string }
	created := make(chan string, 4)
	patches := make(chan patch, 8)
	replied := make(chan incoming, 4)
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	b := bot{
		state: t.TempDir(), logger: zap.NewNop(),
		model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			release := releaseA
			if messages[len(messages)-1].Content == "second" {
				release = releaseB
			}
			select {
			case <-release:
				return "answer", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}),
		cards: &progressCards{
			create: func(_ context.Context, source, status string) (string, error) {
				assert.Equal(t, progressPreparing, status)
				created <- source
				return "card_" + source, nil
			},
			update: func(_ context.Context, id, status string) error {
				patches <- patch{id, status}
				return nil
			},
		},
		reply: func(_ context.Context, in incoming, content string) error {
			assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"answer"}]]}}`, content)
			replied <- in
			return nil
		},
	}
	q := newInbox(t.Context(), b.turn)
	defer q.close()
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_A", "oc_B"}
	event := fixtureEvent(t)
	fixtureGroup(event.Event.Message)
	event.Event.Message.ChatId = new("oc_A")
	event.Event.Message.MessageId = new("om_A")
	event.Event.Message.Content = new(`{"text":"@_user_1 first"}`)
	first, ok := accept(cfg, event)
	require.True(t, ok)
	event.Event.Message.ChatId = new("oc_B")
	event.Event.Message.MessageId = new("om_B")
	event.Event.Message.Content = new(`{"text":"@_user_1 second"}`)
	second, ok := accept(cfg, event)
	require.True(t, ok)
	require.NoError(t, q.submit(first))
	require.NoError(t, q.submit(first))
	require.NoError(t, q.submit(second))
	assert.ElementsMatch(t, []string{"om_A", "om_B"}, []string{receive(t, created), receive(t, created)})
	assert.ElementsMatch(t, []patch{{"card_om_A", progressModel}, {"card_om_B", progressModel}},
		[]patch{receive(t, patches), receive(t, patches)})

	close(releaseB)
	assert.Equal(t, incoming{chat: "oc_B", id: "om_B", text: "second"}, receive(t, replied))
	assert.Equal(t, patch{"card_om_B", progressDone}, receive(t, patches))
	close(releaseA)
	assert.Equal(t, incoming{chat: "oc_A", id: "om_A", text: "first"}, receive(t, replied))
	assert.Equal(t, patch{"card_om_A", progressDone}, receive(t, patches))
	q.close()
	assert.Empty(t, created)
	assert.Empty(t, patches)
	assert.Empty(t, replied)
}

func TestProgressSDKFailuresAllowFinalPost(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		failCreate       bool
		emptyPostReceipt bool
		patchStatus      int
		patchBody        string
		retryAfter       string
		wantPatches      int
	}{
		{name: "success", patchStatus: 200, patchBody: `{"code":0}`, wantPatches: 2},
		{name: "empty final post receipt", emptyPostReceipt: true, patchStatus: 200, patchBody: `{"code":0}`, wantPatches: 2},
		{name: "create rejected", failCreate: true},
		{name: "patch rejected", patchStatus: 400, patchBody: `{"code":230027,"msg":"fixture-secret"}`, wantPatches: 1},
		{name: "message rate limited", patchStatus: 400, patchBody: `{"code":230020}`, wantPatches: 2},
		{name: "HTTP rate limited", patchStatus: 429, patchBody: "rate limited", wantPatches: 2},
		{name: "long retry hint", patchStatus: 429, patchBody: "rate limited", retryAfter: "60", wantPatches: 1},
		{name: "missing code", patchStatus: 200, patchBody: `{}`, wantPatches: 1},
		{name: "null code", patchStatus: 200, patchBody: `{"code":null}`, wantPatches: 1},
		{name: "malformed body", patchStatus: 200, patchBody: `{"code":0`, wantPatches: 1},
		{name: "zero code on HTTP error", patchStatus: 400, patchBody: `{"code":0}`, wantPatches: 1},
	} {
		test := func(t *testing.T) {
			created := make(chan struct{}, 1)
			patchStarted := make(chan struct{}, 1)
			postSent := make(chan struct{})
			var cardUUID, postUUID string
			var creates, patches, posts int
			api := lark.NewClient("cli_progressfixture", "fake-value",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, "feishu.example.invalid", req.URL.Host)
					status, data := http.StatusOK, `{"code":0}`
					header := http.Header{"Content-Type": {"application/json"}}
					switch req.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
						data = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
					case "/open-apis/im/v1/messages/om_fixture/reply":
						assert.Equal(t, http.MethodPost, req.Method)
						var body struct {
							Kind    string `json:"msg_type"`
							Content string `json:"content"`
							Thread  *bool  `json:"reply_in_thread"`
							UUID    string `json:"uuid"`
						}
						assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
						if assert.NotNil(t, body.Thread) {
							assert.False(t, *body.Thread)
						}
						assert.Equal(t, "interactive", body.Kind)
						creates++
						cardUUID = body.UUID
						assert.JSONEq(t, `{"config":{"update_multi":true},"elements":[{"tag":"div","text":{"tag":"plain_text","content":"正在准备对话"}}]}`, body.Content)
						data = `{"code":0,"data":{"message_id":"om_card"}}`
						if scenario.failCreate {
							status, data = 400, `{"code":230027,"msg":"fixture-secret"}`
						}
						created <- struct{}{}
					case "/open-apis/im/v1/messages":
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						var body map[string]string
						assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
						assert.Equal(t, "oc_fixture", body["receive_id"])
						assert.Equal(t, "post", body["msg_type"])
						assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic answer"}]]}}`, body["content"])
						posts++
						postUUID = body["uuid"]
						data = `{"code":0,"data":{"message_id":"om_answer"}}`
						if scenario.emptyPostReceipt {
							data = `{}`
						}
						close(postSent)
					case "/open-apis/im/v1/messages/om_card":
						patches++
						assert.Equal(t, http.MethodPatch, req.Method)
						var body map[string]string
						assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
						assert.Len(t, body, 1)
						want := progressModel
						if scenario.name == "success" && patches == 2 {
							want = progressDone
						} else if scenario.emptyPostReceipt && patches == 2 {
							want = progressFailed
						}
						assert.JSONEq(t, progressContent(want), body["content"])
						if patches == 1 {
							patchStarted <- struct{}{}
							// The post must be sent while this update is still in flight.
							select {
							case <-postSent:
							case <-req.Context().Done():
								assert.Fail(t, "final post waited for the progress request")
								return nil, req.Context().Err()
							}
						}
						status, data = scenario.patchStatus, scenario.patchBody
						if !json.Valid([]byte(data)) {
							header.Set("Content-Type", "text/plain")
						}
						if scenario.retryAfter != "" {
							header.Set("Retry-After", scenario.retryAfter)
						}
					default:
						assert.Fail(t, "unexpected request", req.URL.Path)
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)), Header: header}, nil
				})))
			b := bot{
				state: t.TempDir(), logger: zap.NewNop(), cards: newProgressCards(api),
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					signal := patchStarted
					if scenario.failCreate {
						signal = created
					}
					select {
					case <-signal:
						return "synthetic answer", nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}),
				reply: func(ctx context.Context, in incoming, content string) error {
					return sendPost(ctx, api, in, content)
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*progressInterval)
			defer cancel()
			b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic"})
			assert.Equal(t, 1, creates)
			assert.Equal(t, 1, posts)
			assert.Equal(t, scenario.wantPatches, patches)
			assert.NotEmpty(t, cardUUID)
			assert.NotEmpty(t, postUUID)
			assert.NotEqual(t, cardUUID, postUUID)
		}
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, test)
		})
	}
}

func TestProgressClosesOnCancellation(t *testing.T) {
	created := make(chan struct{}, 1)
	statuses := make(chan string, 4)
	b := bot{
		state: t.TempDir(), logger: zap.NewNop(),
		cards: &progressCards{
			create: func(context.Context, string, string) (string, error) {
				created <- struct{}{}
				return "om_fixturecard", nil
			},
			update: func(ctx context.Context, id, status string) error {
				assert.Equal(t, "om_fixturecard", id)
				assert.NoError(t, ctx.Err())
				_, bounded := ctx.Deadline()
				assert.True(t, bounded)
				statuses <- status
				return nil
			},
		},
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}),
		reply: func(context.Context, incoming, string) error {
			assert.Fail(t, "canceled turn sent a final post")
			return nil
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic"})
	}()
	receive(t, created)
	cancel()
	receive(t, done)
	assert.Equal(t, progressCanceled, receive(t, statuses))
	assert.Empty(t, statuses)
}

func TestProgressCoalescesWhileCardIsBeingCreated(t *testing.T) {
	synctest.Test(t, testProgressCoalescesWhileCardIsBeingCreated)
}

func testProgressCoalescesWhileCardIsBeingCreated(t *testing.T) {
	createStarted := make(chan struct{})
	postStarted := make(chan struct{})
	releasePost := make(chan struct{})
	statuses := make(chan string, 4)
	b := bot{
		state: t.TempDir(), logger: zap.NewNop(),
		cards: &progressCards{
			create: func(ctx context.Context, _ string, _ string) (string, error) {
				close(createStarted)
				select {
				case <-postStarted:
					return "om_fixturecard", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
			update: func(_ context.Context, _ string, status string) error {
				statuses <- status
				return nil
			},
		},
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			select {
			case <-createStarted:
				return "synthetic answer", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}),
		reply: func(ctx context.Context, _ incoming, _ string) error {
			close(postStarted)
			select {
			case <-releasePost:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic"})
	}()
	assert.Equal(t, progressSaving, receive(t, statuses))
	close(releasePost)
	receive(t, done)
	assert.Equal(t, progressDone, receive(t, statuses))
	assert.Empty(t, statuses)
}

func TestProgressClosesAfterHTTPErrorOnCancellation(t *testing.T) {
	synctest.Test(t, testProgressClosesAfterHTTPErrorOnCancellation)
}

func testProgressClosesAfterHTTPErrorOnCancellation(t *testing.T) {
	patchStarted := make(chan struct{})
	var patches int
	api := lark.NewClient("cli_progresscancelfixture", "fake-value",
		lark.WithOpenBaseUrl("https://feishu.example.invalid"),
		lark.WithLogger(quietSDK{}),
		lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, "feishu.example.invalid", req.URL.Host)
			status, data := http.StatusOK, ""
			switch req.URL.Path {
			case "/open-apis/auth/v3/tenant_access_token/internal":
				data = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
			case "/open-apis/im/v1/messages/om_fixture/reply":
				assert.Equal(t, http.MethodPost, req.Method)
				var body struct {
					Kind string `json:"msg_type"`
				}
				if !assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) ||
					!assert.Equal(t, "interactive", body.Kind) {
					return nil, io.ErrUnexpectedEOF
				}
				data = `{"code":0,"data":{"message_id":"om_fixturecard"}}`
			case "/open-apis/im/v1/messages/om_fixturecard":
				assert.Equal(t, http.MethodPatch, req.Method)
				var body map[string]string
				assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
				patches++
				switch patches {
				case 1:
					assert.JSONEq(t, progressContent(progressModel), body["content"])
					close(patchStarted)
					<-req.Context().Done()
					assert.ErrorIs(t, req.Context().Err(), context.Canceled)
					status, data = http.StatusBadRequest, `{"code":230027}`
				case 2:
					assert.JSONEq(t, progressContent(progressCanceled), body["content"])
					assert.NoError(t, req.Context().Err())
					_, bounded := req.Context().Deadline()
					assert.True(t, bounded)
					data = `{"code":0}`
				default:
					assert.Fail(t, "unexpected extra card update")
					return nil, io.ErrUnexpectedEOF
				}
			default:
				assert.Fail(t, "unexpected request", req.URL.Path)
				return nil, io.ErrUnexpectedEOF
			}
			return &http.Response{StatusCode: status,
				Body: io.NopCloser(strings.NewReader(data)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
		})))
	b := bot{
		state: t.TempDir(), logger: zap.NewNop(), cards: newProgressCards(api),
		model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}),
		reply: func(ctx context.Context, in incoming, content string) error {
			return sendPost(ctx, api, in, content)
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.turn(ctx, incoming{chat: "oc_fixture", id: "om_fixture", text: "synthetic"})
	}()
	receive(t, patchStarted)
	cancel()
	receive(t, done)
	assert.Equal(t, 2, patches)
}
