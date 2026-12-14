package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/conversation"
)

func TestFeishuUpstreamTimeoutNotice(t *testing.T) {
	const buildVersion = "v0.0.0-timeout-fixture"
	for i, tc := range []struct {
		name, reason         string
		parentDeadline       bool
		parentCanceled       bool
		shutdownBeforeNotice bool
		shutdownDuringNotice bool
	}{
		{name: "upstream deadline", reason: "upstream_timeout"},
		{name: "parent deadline", reason: "deadline_exceeded", parentDeadline: true},
		{name: "parent canceled", reason: "canceled", parentCanceled: true},
		{name: "service stops before upstream notice", reason: "canceled", shutdownBeforeNotice: true},
		{name: "service stops during upstream notice", reason: "upstream_timeout", shutdownDuringNotice: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantAttempt := !tc.parentDeadline && !tc.parentCanceled && !tc.shutdownBeforeNotice
			recorder, finish := traceFixture(t, true, false)
			core, logs := observer.New(zap.InfoLevel)
			var content string
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				if tc.parentDeadline {
					deadlineCtx, stop := context.WithTimeout(parent, time.Second)
					defer stop()
					parent = deadlineCtx
				}
				postStarted := make(chan struct{})
				var attempts int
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
						nodes, err := decodePostNodes(post.Content)
						if !assert.NoError(t, err) || !assert.Len(t, nodes, 1) {
							return nil, errors.New("invalid diagnostic post")
						}
						assert.Equal(t, "text", nodes[0].Tag)
						content = nodes[0].Text
						deadline, ok := req.Context().Deadline()
						assert.True(t, ok)
						if tc.shutdownDuringNotice && attempts == 1 {
							close(postStarted)
							<-req.Context().Done()
							assert.ErrorIs(t, req.Context().Err(), context.Canceled)
							assert.True(t, time.Now().Before(deadline))
							return nil, req.Context().Err()
						}
						return fixtureResponse(http.StatusOK, `{"code":0,"data":{"message_id":"om_timeout_notice"}}`), nil
					}))))
				b := bot{cfg: fixtureConfig, storage: testChannels(t), logger: zap.New(core),
					telemetry: Telemetry{Recorder: recorder, BuildVersion: buildVersion},
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						deadline, hasDeadline := ctx.Deadline()
						assert.Equal(t, tc.parentDeadline, hasDeadline)
						if tc.parentDeadline {
							assert.Equal(t, time.Second, time.Until(deadline))
							<-ctx.Done()
							return "", ctx.Err()
						}
						request, stop := context.WithTimeout(ctx, time.Second)
						defer stop()
						<-request.Done()
						assert.NoError(t, ctx.Err())
						if tc.parentCanceled {
							cancel(nil)
						} else if tc.shutdownBeforeNotice {
							cancel(conversation.ErrShutdown)
						}
						return "", request.Err()
					}),
					reply: func(context.Context, incoming, string) error {
						t.Error("timed-out model work attempted a final answer")
						return nil
					},
					notice: func(ctx context.Context, in incoming, content string) error {
						assert.True(t, wantAttempt, "canceled turn should not call the notice sender")
						phase := debugTracker(ctx).Read()
						assert.True(t, phase.Active)
						assert.Equal(t, busyturn.Send, phase.Phase)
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
				if wantAttempt {
					assert.Equal(t, 1, attempts)
				} else {
					assert.Zero(t, attempts)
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
			if wantAttempt {
				assert.Contains(t, content, "排障编号："+id+" · "+tc.reason)
				assert.Contains(t, content, buildVersion)
			}
			failures := logs.FilterMessage("Feishu turn notice failed").All()
			if tc.shutdownDuringNotice {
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
