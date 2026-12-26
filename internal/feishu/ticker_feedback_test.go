package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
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
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/storage/sqlite/storetest"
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
		{mode: "shutdown"},
		{mode: "upstream timeout", private: true},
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
		isNotice := mode == "model failure" || mode == "notice failure" || mode == "upstream timeout"
		reason := "codex_quota"
		if mode == "upstream timeout" {
			reason = "deadline_exceeded"
		}
		t.Run(name, func(t *testing.T) {
			cfg := fixtureConfig
			cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
			store, channels := storetest.Open(t, t.TempDir())
			core, logs := observer.New(zap.WarnLevel)
			logger := zap.New(core)
			var telemetry Telemetry
			telemetry.BuildVersion = "fixture-version"
			const privateError = "synthetic provider credential"
			modelFailure := fmt.Errorf("%s: %w", privateError, codex.ErrQuota)
			loggedNoticeID := func(t *testing.T) string {
				t.Helper()
				entries := logs.FilterMessage("timer turn failed").All()
				if !assert.Len(t, entries, 1) {
					return ""
				}
				fields := entries[0].ContextMap()
				id, _ := fields["turn_id"].(string)
				assert.NotEmpty(t, id)
				assert.Equal(t, reason, fields["reason"])
				assert.NotContains(t, fmt.Sprint(fields), privateError)
				return id
			}
			var exportedSpans func() []*tracepb.Span
			if mode == "model failure" {
				telemetry.Recorder, exportedSpans = traceFixture(t, true, false)
				require.NotNil(t, telemetry.Recorder)
			}
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				var tracker busyturn.Tracker[string]
				in := incoming{chat: "oc_group", group: true}
				if tc.private {
					in = incoming{chat: "oc_private"}
				}
				scope := scopeFor(fixtureConfig, in)
				key := bindFeishuFixture(t, channels, scope).Key
				mapping := feishuMapping{Scope: scope, Key: key}
				bound := fixtureText(t, store, mapping)
				for _, event := range progresstest.TimerBatch() {
					var expires *time.Time
					if event.Last {
						expires = &event.ScheduledAt
					}
					require.NoError(t, bound.SetTicker(ctx, key, conversation.Ticker{
						Name: event.Name, Description: event.Description, NextAt: event.ScheduledAt,
						ExpiresAt: expires, IntervalMinutes: 3,
					}))
					fired, err := store.FireTickers(ctx, resolveFixtureScope(t, store, scope), event.ScheduledAt, 1)
					require.NoError(t, err)
					require.Equal(t, 1, fired)
				}

				var mu sync.Mutex
				var order []string
				var cardUUID string
				record := func(step string) {
					mu.Lock()
					order = append(order, step)
					mu.Unlock()
				}
				snapshot := func() []string {
					mu.Lock()
					defer mu.Unlock()
					return append([]string(nil), order...)
				}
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
							record("update")
							assert.Equal(t, "/open-apis/im/v1/messages/om_timer", req.URL.Path)
							assert.JSONEq(t, progressContent(progresstest.TimerLines+"\n08:00:01 💭 complete"), body["content"])
							return tickerFixtureResponse(`{"code":0}`), nil
						}
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						assert.Equal(t, scope.ChatID, body["receive_id"])
						assert.NotEmpty(t, body["uuid"])
						if body["msg_type"] == "interactive" {
							mu.Lock()
							order = append(order, "card")
							cardUUID = body["uuid"]
							mu.Unlock()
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
						mu.Lock()
						progressUUID := cardUUID
						mu.Unlock()
						assert.NotEmpty(t, progressUUID)
						assert.NotEqual(t, progressUUID, body["uuid"])
						if mode == "final failure" && strings.Contains(body["content"], "final_send_unconfirmed") {
							record("notice")
							assert.Contains(t, body["content"], "飞书未确认正文送达")
							return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"message_id":"om_notice","chat_id":%q}}`, scope.ChatID)), nil
						}
						if isNotice {
							record("notice")
							nodes, err := decodePostNodes(body["content"])
							if !assert.NoError(t, err) || !assert.Len(t, nodes, 1) {
								return nil, errors.New("invalid diagnostic post")
							}
							assert.Equal(t, "text", nodes[0].Tag)
							text := nodes[0].Text
							assert.Contains(t, text, "排障编号："+loggedNoticeID(t)+" · "+reason)
							assert.Contains(t, text, "fixture-version")
							want := modelFailure.Error()
							if mode == "upstream timeout" {
								want = context.DeadlineExceeded.Error()
							}
							assert.Contains(t, text, "本地错误：\n"+want+"\n\n发生时间：")
							if mode == "notice failure" {
								return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
							}
						} else {
							record("final")
							assert.Equal(t, "answer", assertSingleMarkdownPost(t, body["content"]))
							if mode == "final failure" {
								return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
							}
						}
						return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"message_id":"om_post","chat_id":%q}}`, scope.ChatID)), nil
					})))
				b := bot{cfg: cfg, storage: channels, logger: logger, telemetry: telemetry,
					cards: newProgressCards(api),
					timerPost: func(ctx context.Context, chat, wireKey, content string) error {
						if isNotice {
							assert.Contains(t, wireKey, "\x00turn_error")
						}
						phase := tracker.Read()
						assert.True(t, phase.Active)
						assert.Equal(t, busyturn.Send, phase.Phase)
						return createPost(ctx, api, chat, wireKey, content)
					},
					notice: func(context.Context, incoming, string) error {
						t.Error("timer used inbound notice route")
						return nil
					},
					react: func(context.Context, string) { t.Error("timer sent a reaction") },
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						encode := func() ([]byte, error) { return []byte("{}"), nil }
						_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode)
						require.NoError(t, err)
						// Committing dispatch makes the batch visible to the card worker.
						record("model")
						work, release, err := conversation.DispatchModelRequest(ctx)
						require.NoError(t, err)
						defer release()
						switch mode {
						case "model failure", "notice failure":
							return "", modelFailure
						case "revoked after claim":
							// The card worker is idle before its first tick. The finish
							// signal then synchronizes the authorization change.
							synctest.Wait()
							cfg.GroupChatIDs[0] = "oc_revoked"
							return "", codex.ErrQuota
						case "upstream timeout":
							request, cancel := context.WithTimeout(work, 2*progressInterval)
							defer cancel()
							<-request.Done()
							return "", request.Err()
						case "canceled":
							cancel(nil)
							return "", context.Canceled
						case "shutdown":
							cancel(conversation.ErrShutdown)
							return "", context.DeadlineExceeded
						case "success":
							time.Sleep(progressInterval + time.Millisecond)
							synctest.Wait()
							conversation.ReportReasoningSummary(work, "complete")
						case "wrong card chat":
							time.Sleep(progressInterval + time.Millisecond)
							synctest.Wait()
							conversation.ReportReasoningSummary(work, "must not patch another chat")
						}
						return conversation.FilterFinalReply(ctx, artifactFinalText("answer", "document", "private-fixture.pdf")), nil
					}),
				}
				wake := tickerWake{mapping: mapping}
				// A valid but wrong chat sharing this key must not claim or send.
				wrong := wake
				wrong.mapping.Scope.ChatID = "oc_other"
				b.timerTurn(ctx, wrong)
				require.Empty(t, snapshot())
				require.Len(t, readTickerFixtureEvents(t, store, mapping), 2)
				require.True(t, time.Now().Equal(progresstest.TimerDisplayTime))
				b.timerTurn(queuedTurnContext{Context: ctx, lane: &lane{debug: laneDebug{tracker: &tracker}}}, wake)
				b.timerTurn(t.Context(), wake)
				synctest.Wait()
				assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
				assert.Len(t, handoffFixtureTurns(t, store, mapping), 1)
				switch mode {
				case "success":
					assert.Equal(t, []string{"model", "card", "update", "final"}, snapshot())
				case "model failure", "notice failure", "upstream timeout":
					assert.Equal(t, []string{"model", "card", "notice"}, snapshot())
				case "canceled", "shutdown", "revoked after claim":
					assert.Equal(t, []string{"model"}, snapshot())
				case "final failure":
					assert.Equal(t, []string{"model", "card", "final", "notice"}, snapshot())
				default:
					assert.Equal(t, []string{"model", "card", "final"}, snapshot())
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
			if exportedSpans != nil {
				var roots []*tracepb.Span
				for _, span := range exportedSpans() {
					assert.NotContains(t, span.String(), privateError)
					if span.GetName() == "feishu.timer" {
						roots = append(roots, span)
					}
				}
				require.Len(t, roots, 1, "exported timer root spans")
				root := roots[0]
				assert.Len(t, root.GetTraceId(), 16)
				assert.Len(t, root.GetSpanId(), 8)
				assert.Empty(t, root.GetParentSpanId())
				assert.NotZero(t, root.GetStartTimeUnixNano())
				assert.GreaterOrEqual(t, root.GetEndTimeUnixNano(), root.GetStartTimeUnixNano())
				assert.Equal(t, tracepb.Status_STATUS_CODE_ERROR, root.GetStatus().GetCode())
				assert.Equal(t, "request_failed", root.GetStatus().GetMessage())
				assert.Equal(t, loggedNoticeID(t), spanFields(root)["langfuse.observation.metadata.turn_id"])
				var committed bool
				for _, event := range root.GetEvents() {
					if event.GetName() == "history.commit_ticker_dispatch" {
						for _, field := range event.GetAttributes() {
							committed = committed || field.GetKey() == "outcome" && field.GetValue().GetStringValue() == "saved"
						}
					}
				}
				assert.True(t, committed, "trace should include the durable timer dispatch")
			}
		})
	}
}
