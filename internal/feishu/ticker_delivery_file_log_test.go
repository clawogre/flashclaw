package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/model"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestFeishuTimerFileLogLinksClaimModelAndPostReceipt(t *testing.T) {
	for outcome, receipt := range map[string]string{
		"acknowledged": `{"code":0,"data":{"message_id":"om_receipt","chat_id":"oc_group"}}`,
		"unconfirmed":  `{"code":0,"data":{"message_id":"om_receipt","chat_id":"oc_other"}}`,
	} {
		t.Run(outcome, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "log")
			daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
			require.NoError(t, err)
			defer func() { assert.NoError(t, daily.Close()) }()
			ctx := servicelog.WithLogger(t.Context(), daily.Logger())
			store, channels := storetest.Open(t, t.TempDir())
			mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true}), tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "synthetic", "fixture", &http.Client{
				Transport: skillTransport(func(*http.Request) (*http.Response, error) {
					return tickerFixtureResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"timer complete"}}]}`), nil
				}),
			})
			require.NoError(t, err)
			api := lark.NewClient("cli_timerfile", "synthetic", lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
					}
					assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
					return tickerFixtureResponse(receipt), nil
				})))
			b := bot{cfg: fixtureConfig, storage: channels, model: provider, logger: daily.Logger(),
				timerPost: func(ctx context.Context, chat, key, content string) error {
					return createPost(ctx, api, chat, key, content)
				}}
			q := newInbox(ctx, b.cfg, nil)
			defer q.close()
			q.handleTimer = b.timerTurn
			require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: mapping}))
			q.workers.Wait()

			paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
			require.NoError(t, err)
			rows := make(map[string][]map[string]any)
			for _, path := range paths {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
					var row map[string]any
					require.NoError(t, json.Unmarshal([]byte(line), &row))
					msg, _ := row["msg"].(string)
					rows[msg] = append(rows[msg], row)
				}
			}
			claims, handoffs, requests, posts := rows["ticker event claim finished"], rows["ticker event model handoff"], rows["model request dispatch"], rows["Feishu post delivery"]
			require.Len(t, claims, 1)
			require.Len(t, handoffs, 1)
			require.Len(t, requests, 1)
			if outcome == "unconfirmed" {
				require.Len(t, posts, 4)
				assert.NotEqual(t, posts[1]["request_uuid"], posts[3]["request_uuid"], "notice must not resend the answer")
				assert.NotEmpty(t, rows["Feishu final reply error notice failed"])
			} else {
				require.Len(t, posts, 2)
			}
			assert.Equal(t, true, claims[0]["claimed"])
			require.NotEmpty(t, claims[0]["event_id"])
			assert.Equal(t, claims[0]["event_id"], handoffs[0]["event_id"])
			require.NotEmpty(t, handoffs[0]["request_id"])
			assert.Equal(t, handoffs[0]["request_id"], requests[0]["request_id"])
			turn := claims[0]["turn_id"]
			require.NotEmpty(t, turn)
			assert.Equal(t, turn, handoffs[0]["turn_id"])
			assert.Equal(t, turn, posts[1]["turn_id"])
			assert.Equal(t, mapping.Scope.ChatID, posts[1]["chat_id"])
			assert.Equal(t, outcome, posts[1]["outcome"])
			assert.Equal(t, "om_receipt", posts[1]["message_id"])
		})
	}
}
