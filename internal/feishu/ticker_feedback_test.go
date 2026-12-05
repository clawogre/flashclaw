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
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/turnprogress/progresstest"
)

func TestFeishuClaimedTimerFeedback(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		private bool
	}{
		{mode: "success"},
		{mode: "model failure"},
		{mode: "notice failure", private: true},
		{mode: "canceled"},
		{mode: "worker timeout", private: true},
		{mode: "revoked after claim"},
		{mode: "card failure"},
		{mode: "wrong card chat", private: true},
		{mode: "slow card"},
		{mode: "final failure", private: true},
		{mode: "success", private: true},
	} {
		mode := tc.mode
		name := mode + "/group"
		if tc.private {
			name = mode + "/private"
		}
		isNotice := mode == "model failure" || mode == "notice failure" || mode == "worker timeout"
		reason := "codex_quota"
		if mode == "worker timeout" {
			reason = "deadline_exceeded"
		}
		t.Run(name, func(t *testing.T) {
			store, reader := openTickerFixture(t)
			imageRoot := t.TempDir()
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core)
			var telemetry Telemetry
			telemetry.BuildVersion = "fixture-version"
			checkTrace := func(string) {}
			if mode == "model failure" {
				recorder, spans := traceFixture(t, false, false)
				telemetry.Recorder = recorder
				checkTrace = func(id string) {
					for _, span := range spans() {
						if span.Name == "feishu.timer" {
							assert.Equal(t, id, spanFields(span)["langfuse.observation.metadata.turn_id"])
							assert.Equal(t, "request_failed", span.GetStatus().GetMessage())
							return
						}
					}
					t.Error("missing timer trace")
				}
			}
			var noticeID string
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				in := incoming{chat: "oc_group", group: true}
				if tc.private {
					in = incoming{chat: "oc_private"}
				}
				scope := scopeFor(fixtureConfig, in)
				key, err := store.ResolveFeishuKey(ctx, scope)
				require.NoError(t, err)
				mapping := sqlite.FeishuMapping{Scope: scope, Key: key}
				history := NewHistory(store, fixtureConfig, logger)
				bound, err := store.BindFeishuTickers(ctx, key, scope, history.authorize)
				require.NoError(t, err)
				for _, event := range progresstest.TimerBatch() {
					var expires *time.Time
					if event.Last {
						expires = &event.ScheduledAt
					}
					require.NoError(t, bound.SetTicker(ctx, key, conversation.Ticker{
						Name: event.Name, Description: event.Description, NextAt: event.ScheduledAt,
						ExpiresAt: expires, IntervalMinutes: 3,
					}))
					fired, err := bound.FireTickers(ctx, event.ScheduledAt, 1)
					require.NoError(t, err)
					require.Equal(t, 1, fired)
				}

				const privateError = "synthetic provider credential"
				var order []string
				var cardUUID string
				api := lark.NewClient("cli_timerfeedback", "synthetic",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
							return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
						}
						var body map[string]string
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						if req.Method == http.MethodPatch {
							order = append(order, "update")
							assert.Equal(t, "/open-apis/im/v1/messages/om_timer", req.URL.Path)
							assert.JSONEq(t, progressContent(progresstest.TimerLines+"\n08:00 🧠 complete"), body["content"])
							return tickerFixtureResponse(`{"code":0}`), nil
						}
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						assert.Equal(t, scope.ChatID, body["receive_id"])
						assert.NotEmpty(t, body["uuid"])
						if body["msg_type"] == "interactive" {
							order = append(order, "card")
							cardUUID = body["uuid"]
							assert.JSONEq(t, progressContent(progresstest.TimerLines), body["content"])
							switch mode {
							case "slow card":
								<-req.Context().Done()
								return nil, req.Context().Err()
							case "card failure":
								return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
							case "wrong card chat":
								return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_timer","chat_id":"oc_other"}}`), nil
							default:
								return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"message_id":"om_timer","chat_id":%q}}`, scope.ChatID)), nil
							}
						}
						assert.Equal(t, "post", body["msg_type"])
						assert.NotEqual(t, cardUUID, body["uuid"])
						if isNotice {
							order = append(order, "notice")
							assert.Contains(t, body["content"], "排障编号："+noticeID+" · "+reason)
							assert.Contains(t, body["content"], "fixture-version")
							assert.NotContains(t, body["content"], privateError)
							if mode == "notice failure" {
								return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
							}
						} else {
							order = append(order, "final")
							assert.Equal(t, richText("answer"), body["content"])
							if mode == "final failure" {
								return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
							}
						}
						return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_post"}}`), nil
					})))
				b := bot{cfg: fixtureConfig, history: history, imageRoot: imageRoot, logger: logger, telemetry: telemetry,
					cards: newProgressCards(api),
					timerPost: func(ctx context.Context, chat, wireKey, content string) error {
						if isNotice {
							entry := logs.FilterMessage("timer turn failed").All()
							if assert.Len(t, entry, 1) {
								noticeID, _ = entry[0].ContextMap()["turn_id"].(string)
								assert.NotEmpty(t, noticeID)
								assert.NotContains(t, fmt.Sprint(entry[0].ContextMap()), privateError)
							}
							assert.Contains(t, wireKey, "\x00turn_error")
						}
						return createPost(ctx, api, chat, wireKey, content)
					},
					notice: func(context.Context, incoming, string) error {
						t.Error("timer used inbound notice route")
						return nil
					},
					react: func(context.Context, string) { t.Error("timer sent a reaction") },
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						encode := func() ([]byte, error) { return []byte("{}"), nil }
						_, err := conversation.PrepareModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode)
						require.NoError(t, err)
						work, release, err := conversation.DispatchModelRequest(ctx)
						require.NoError(t, err)
						defer release()
						order = append(order, "model")
						switch mode {
						case "model failure", "notice failure":
							return "", fmt.Errorf("%s: %w", privateError, codex.ErrQuota)
						case "revoked after claim":
							history.cfg.GroupChatIDs = nil
							return "", codex.ErrQuota
						case "worker timeout":
							<-work.Done()
							return "", work.Err()
						case "canceled":
							cancel()
							return "", context.Canceled
						case "success":
							time.Sleep(progressInterval + time.Millisecond)
							synctest.Wait()
							conversation.ReportReasoningSummary(work, "complete")
						case "wrong card chat":
							time.Sleep(progressInterval + time.Millisecond)
							synctest.Wait()
							conversation.ReportReasoningSummary(work, "must not patch another chat")
						}
						return "answer", nil
					}),
				}
				wake := tickerWake{mapping: mapping}
				// A valid but wrong chat sharing this key must not claim or send.
				wrong := wake
				wrong.mapping.Scope.ChatID = "oc_other"
				b.timerTurn(ctx, wrong)
				require.Empty(t, order)
				require.Len(t, readTickerFixtureEvents(t, reader, mapping), 2)
				require.True(t, time.Now().Equal(progresstest.TimerDisplayTime))
				work, stop := context.WithTimeoutCause(ctx, turnTimeout, errTurnTimeout)
				defer stop()
				b.timerTurn(queuedTurnContext{Context: work, parent: ctx}, wake)
				b.timerTurn(t.Context(), wake)
				synctest.Wait()
				assert.Empty(t, readTickerFixtureEvents(t, reader, mapping))
				assert.Len(t, handoffFixtureTurns(t, store, mapping), 1)
				switch mode {
				case "success":
					assert.Equal(t, []string{"model", "card", "update", "final"}, order)
				case "model failure", "notice failure", "worker timeout":
					assert.Equal(t, []string{"model", "card", "notice"}, order)
				case "canceled", "revoked after claim":
					assert.Equal(t, []string{"model"}, order)
				default:
					assert.Equal(t, []string{"model", "card", "final"}, order)
				}
				switch mode {
				case "final failure":
					assert.Equal(t, 1, logs.FilterMessage("Feishu reply failed").Len())
					assert.Zero(t, logs.FilterMessage("timer turn failed").Len())
				case "notice failure":
					assert.Equal(t, 1, logs.FilterMessage("Feishu timer notice failed").Len())
					assert.Zero(t, logs.FilterMessage("Feishu reply failed").Len())
				}
			})
			checkTrace(noticeID)
		})
	}
}
