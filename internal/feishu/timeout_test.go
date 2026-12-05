package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
)

func TestFeishuQueueTimeoutNotice(t *testing.T) {
	const buildVersion = "v0.0.0-timeout-fixture"
	for i, tc := range []struct {
		name, reason          string
		upstream              bool
		cancelBeforeNotice    bool
		shutdownDuringNotice  bool
		blockUntilNoticeLimit bool
	}{
		{name: "queue deadline", reason: "turn_timeout"},
		{name: "upstream deadline", reason: "upstream_timeout", upstream: true},
		{name: "parent canceled before notice", reason: "canceled", cancelBeforeNotice: true},
		{name: "service stops during notice", reason: "turn_timeout", shutdownDuringNotice: true},
		{name: "notice deadline", reason: "turn_timeout", blockUntilNoticeLimit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, finish := traceFixture(t, true, false)
			core, logs := observer.New(zap.InfoLevel)
			var content string
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				postStarted := make(chan struct{})
				var attempts int
				var turnDeadline time.Time
				api := lark.NewClient(fmt.Sprintf("cli_timeoutfixture%d", i), fixtureConfig.AppSecret,
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(newImageBoundHTTPClient(traceTransport(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
							return fixtureResponse(http.StatusOK, syntheticImageToken), nil
						}
						attempts++
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						var post struct {
							Chat    string `json:"receive_id"`
							Type    string `json:"msg_type"`
							Content string `json:"content"`
						}
						if err := json.NewDecoder(req.Body).Decode(&post); err != nil {
							return nil, err
						}
						assert.Equal(t, "oc_private", post.Chat)
						assert.Equal(t, "post", post.Type)
						assert.NoError(t, req.Context().Err())
						content = post.Content
						deadline, ok := req.Context().Deadline()
						assert.True(t, ok)
						if tc.upstream {
							assert.True(t, time.Now().Before(turnDeadline))
						} else {
							assert.False(t, time.Now().Before(turnDeadline))
							assert.Equal(t, timeoutNoticeLimit, time.Until(deadline))
						}
						if tc.shutdownDuringNotice && attempts == 1 {
							close(postStarted)
							<-req.Context().Done()
							assert.ErrorIs(t, req.Context().Err(), context.Canceled)
							assert.True(t, time.Now().Before(deadline))
							return nil, req.Context().Err()
						}
						if tc.blockUntilNoticeLimit {
							<-req.Context().Done()
							assert.ErrorIs(t, req.Context().Err(), context.DeadlineExceeded)
							return nil, req.Context().Err()
						}
						return fixtureResponse(http.StatusOK, `{"code":0,"data":{"message_id":"om_timeout_notice"}}`), nil
					}))))
				b := bot{cfg: fixtureConfig, history: testHistory(t, fixtureConfig), imageRoot: filepath.Join(t.TempDir(), "images"), logger: zap.New(core),
					telemetry: Telemetry{Recorder: recorder, BuildVersion: buildVersion},
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						var ok bool
						turnDeadline, ok = ctx.Deadline()
						assert.True(t, ok)
						assert.Equal(t, turnTimeout, time.Until(turnDeadline))
						if tc.upstream {
							request, stop := context.WithTimeout(ctx, time.Second)
							defer stop()
							<-request.Done()
							assert.NoError(t, ctx.Err())
							return "", request.Err()
						}
						<-ctx.Done()
						assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
						if tc.cancelBeforeNotice {
							cancel(nil)
						}
						return "", ctx.Err()
					}),
					reply: func(context.Context, incoming, string) error {
						t.Error("timed-out model work attempted a final answer")
						return nil
					},
					notice: func(ctx context.Context, in incoming, content string) error {
						return sendNoticePost(ctx, api, in, content)
					},
				}
				done := make(chan struct{})
				q := newInbox(parent, b.cfg, func(ctx context.Context, in incoming) {
					defer close(done)
					b.turn(ctx, in)
				})
				defer q.close()
				require.NoError(t, b.receiver(q)(parent, fixtureEvent(t)))
				if tc.shutdownDuringNotice {
					select {
					case <-postStarted:
						cancel(conversation.ErrShutdown)
					case <-done:
						t.Error("turn ended before the notice reached the transport")
					}
				}
				<-done
				if tc.cancelBeforeNotice {
					assert.Zero(t, attempts)
				} else {
					assert.Equal(t, 1, attempts)
				}
			})

			entries := logs.FilterMessage("Feishu turn failed").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			id, ok := fields["turn_id"].(string)
			require.True(t, ok)
			assert.NotEmpty(t, id)
			assert.Equal(t, buildVersion, fields["version"])
			assert.Equal(t, tc.reason, fields["reason"])
			if !tc.cancelBeforeNotice {
				assert.Contains(t, content, "排障编号："+id+" · "+tc.reason)
				assert.Contains(t, content, buildVersion)
			}
			failures := logs.FilterMessage("Feishu turn notice failed").All()
			if tc.shutdownDuringNotice || tc.blockUntilNoticeLimit {
				require.Len(t, failures, 1)
				assert.Equal(t, id, failures[0].ContextMap()["turn_id"])
			} else {
				assert.Empty(t, failures)
			}
			spans := finish()
			require.Len(t, spans, 1)
			assert.Equal(t, "feishu.turn", spans[0].GetName())
			assert.Equal(t, id, spanFields(spans[0])["langfuse.observation.metadata.turn_id"])
			assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, spans[0].GetStatus().GetCode())
		})
	}
}
