package feishu

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flashclaw/internal/conversation"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestFeishuStartReaction(t *testing.T) {
	for _, tc := range []struct {
		name      string
		group     bool
		denied    bool
		noMention bool
		claimed   bool
		status    int
		response  string
	}{
		{name: "private", status: http.StatusOK, response: `{"code":0}`},
		{name: "authorized group", group: true, status: http.StatusOK, response: `{"code":0}`},
		{name: "denied sender", denied: true},
		{name: "group without mention", group: true, noMention: true},
		{name: "already claimed", claimed: true},
		{name: "permission error", status: http.StatusForbidden, response: `{"code":99991672}`},
		{name: "rate limited", status: http.StatusTooManyRequests, response: `{"code":99991400}`},
		{name: "request timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const source = "om_reactionSource"
			state, err := prepareHistory(filepath.Join(t.TempDir(), "feishu"), fixtureConfig)
			require.NoError(t, err)
			started := make(chan struct{})
			acknowledged := make(chan struct{})
			timedOut := make(chan struct{})
			var requests []string
			api := lark.NewClient("cli_reactionfixture", "fake-value",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					assert.Equal(t, http.MethodPost, req.Method)
					headers := http.Header{"Content-Type": {"application/json"}}
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return &http.Response{StatusCode: http.StatusOK, Header: headers,
							Body: io.NopCloser(strings.NewReader(`{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`))}, nil
					}
					requests = append(requests, req.URL.Path)
					payload, err := io.ReadAll(req.Body)
					if assert.NoError(t, err) {
						assert.JSONEq(t, `{"reaction_type":{"emoji_type":"StatusFlashOfInspiration"}}`, string(payload))
					}
					_, hasDeadline := req.Context().Deadline()
					if !assert.True(t, hasDeadline) {
						return nil, context.DeadlineExceeded
					}
					if tc.status == 0 {
						close(started)
						<-req.Context().Done()
						close(timedOut)
						select {
						case <-acknowledged:
						default:
							assert.Fail(t, "event acknowledgement waited for the reaction")
						}
						assert.ErrorIs(t, req.Context().Err(), context.DeadlineExceeded)
						return nil, req.Context().Err()
					}
					headers.Set("Retry-After", "60")
					return &http.Response{StatusCode: tc.status, Header: headers,
						Body: io.NopCloser(strings.NewReader(tc.response))}, nil
				})))
			var replies []incoming
			b := bot{
				cfg: fixtureConfig, state: state, logger: zap.NewNop(),
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					if tc.status == 0 {
						select {
						case <-started:
						case <-ctx.Done():
							return "", ctx.Err()
						}
					}
					return "synthetic answer", nil
				}),
				react: func(ctx context.Context, id string) { sendStartReaction(ctx, api, id) },
				reply: func(_ context.Context, in incoming, content string) error {
					if tc.status == 0 {
						select {
						case <-timedOut:
							assert.Fail(t, "final reply waited for the reaction")
						default:
						}
					}
					replies = append(replies, in)
					assert.JSONEq(t, richText("synthetic answer"), content)
					return nil
				},
			}

			e := fixtureEvent(t)
			e.Event.Message.MessageId = new(source)
			if tc.group {
				fixtureGroup(e.Event.Message)
			}
			if tc.denied {
				e.Event.Sender.SenderId.OpenId = new("ou_other")
			}
			if tc.noMention {
				e.Event.Message.Content = new(`{"text":"hello"}`)
				e.Event.Message.Mentions = nil
			}
			want := incoming{chat: "oc_private", id: source, text: "hello", privateAuthorized: !tc.group}
			if tc.group {
				want.chat = "oc_group"
				want.group = true
			}
			got, accepted := accept(b.cfg, e)
			require.Equal(t, !tc.denied && !tc.noMention, accepted)
			if accepted {
				assert.Equal(t, want, got)
			}
			if tc.claimed {
				claimed, err := b.claim(want)
				require.NoError(t, err)
				require.True(t, claimed)
			}

			finished := make(chan struct{}, 2)
			q := newInbox(ctx, func(ctx context.Context, in incoming) {
				b.turn(ctx, in)
				finished <- struct{}{}
			})
			defer q.close()
			handle := b.receiver(q)
			require.NoError(t, handle(ctx, e))
			close(acknowledged)
			if tc.denied || tc.noMention {
				q.mu.Lock()
				admitted := len(q.seen)
				q.mu.Unlock()
				assert.Zero(t, admitted)
			} else {
				receive(t, finished)
				e.EventV2Base.Header.EventID = "redelivery"
				require.NoError(t, handle(ctx, e))
				q.workers.Wait()
				assert.Empty(t, finished)
			}
			q.close()
			if accepted {
				assert.FileExists(t, b.receiptPath(want))
			}
			if tc.denied || tc.noMention || tc.claimed {
				_, err := os.Stat(b.historyPath(want.chat))
				assert.ErrorIs(t, err, os.ErrNotExist)
				assert.Empty(t, requests)
				assert.Empty(t, replies)
			} else {
				assert.Equal(t, []string{"/open-apis/im/v1/messages/" + source + "/reactions"}, requests)
				assert.Equal(t, []incoming{want}, replies)
			}
		})
	}
}
