package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
)

func TestFeishuLongQueuedTurn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shutdown bool
	}{
		{name: "final post after two successful waits"},
		{name: "service shutdown during second wait", shutdown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				intake, stop := context.WithCancel(t.Context())
				defer stop()
				work, _, observeStop, closeService := conversation.ServiceShutdown(intake)
				defer closeService()
				channels := testChannels(t)
				var requestTimes []time.Duration
				var start time.Time
				provider, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "Feishu long turn fixture",
					&http.Client{Timeout: 45 * time.Second, Transport: skillTransport(func(req *http.Request) (*http.Response, error) {
						defer req.Body.Close()
						var body struct {
							Messages []struct{ Role, Content string }
						}
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						requestTimes = append(requestTimes, time.Since(start))
						var results []string
						for _, message := range body.Messages {
							if message.Role == "tool" {
								results = append(results, message.Content)
							}
						}
						step := len(requestTimes)
						assert.Len(t, results, step-1)
						for _, result := range results {
							assert.JSONEq(t, `{"reason":"timeout"}`, result)
						}
						switch step {
						case 1, 2:
							response := fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"wait_%d","type":"function","function":{"name":"wait_for","arguments":"{\"seconds\":360}"}}]}}]}`, step)
							return fixtureResponse(http.StatusOK, response), nil
						case 3:
							return fixtureResponse(http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Long turn answer"}}]}`), nil
						default:
							return nil, fmt.Errorf("unexpected model request %d", step)
						}
					})})
				require.NoError(t, err)
				var posts, notices int
				api := lark.NewClient("cli_longturnfixture", fixtureConfig.AppSecret,
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(newImageBoundHTTPClient(traceTransport(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
							return fixtureResponse(http.StatusOK, syntheticImageToken), nil
						}
						posts++
						deadline, bounded := req.Context().Deadline()
						assert.True(t, bounded)
						assert.Equal(t, sdkRequestTimeout, time.Until(deadline))
						assert.Equal(t, 12*time.Minute, time.Since(start))
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						var body map[string]string
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						assert.Equal(t, "oc_private", body["receive_id"])
						assert.Equal(t, "post", body["msg_type"])
						assert.JSONEq(t, richText("Long turn answer"), body["content"])
						return fixtureResponse(http.StatusOK, `{"code":0,"data":{"message_id":"om_long_turn"}}`), nil
					}))))
				b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), model: provider,
					reply: func(ctx context.Context, in incoming, content string) error {
						return sendPost(ctx, api, in, content)
					},
					notice: func(context.Context, incoming, string) error {
						notices++
						return nil
					},
				}
				q, closeInbox := b.startInboxWithIntake(work, intake, observeStop)
				defer closeInbox()
				start = time.Now()
				require.NoError(t, b.receiver(q)(intake, fixtureEvent(t)))
				synctest.Wait()
				require.Equal(t, []time.Duration{0}, requestTimes)
				time.Sleep(11 * time.Minute)
				synctest.Wait()
				require.Equal(t, []time.Duration{0, 6 * time.Minute}, requestTimes)
				require.Zero(t, posts)
				require.Zero(t, notices)
				if tc.shutdown {
					stop()
					observeStop()
					q.workers.Wait()
					assert.Equal(t, 11*time.Minute, time.Since(start))
					assert.Equal(t, []time.Duration{0, 6 * time.Minute}, requestTimes)
					assert.Zero(t, posts)
				} else {
					q.workers.Wait()
					assert.Equal(t, []time.Duration{0, 6 * time.Minute, 12 * time.Minute}, requestTimes)
					assert.Equal(t, 1, posts)
				}
				assert.Zero(t, notices)
			})
		})
	}
}
