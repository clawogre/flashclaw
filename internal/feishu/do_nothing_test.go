package feishu

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
)

func TestFeishuDoNothing(t *testing.T) {
	for _, scenario := range []struct {
		name                    string
		group, earlier, invalid bool
		noCards, unauthorized   bool
		waitForFollowUp         bool
		overflow, fullCard      bool
	}{
		{name: "private creates card"},
		{name: "silent completion preserves a full summary card", fullCard: true},
		{name: "silent completion survives skipped summary overflow", overflow: true},
		{name: "group creates card", group: true},
		{name: "private updates card", earlier: true},
		{name: "same-chat follow-up then silent completion", earlier: true, waitForFollowUp: true},
		{name: "group updates card", group: true, earlier: true},
		{name: "invalid reason continues to final reply", group: true, invalid: true},
		{name: "silent without cards", noCards: true},
		{name: "unapproved group", group: true, unauthorized: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := fixtureConfig
				if scenario.unauthorized {
					cfg.GroupChatIDs = nil
				}
				event := fixtureEvent(t)
				if scenario.group {
					fixtureGroup(event.Event.Message)
				}
				source, chat := value(event.Event.Message.MessageId), value(event.Event.Message.ChatId)
				args := `{"reason":"**Already done**\r\n<ready>\u2028No action"}`
				if scenario.invalid {
					args = `{"reason":" \t\u2003"}`
				}
				encodedArgs, err := json.Marshal(args)
				require.NoError(t, err)
				const followUp = "The answer is violet"
				type message struct{ Role, Content string }
				silentCall := `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_silent","type":"function","function":{"name":"do_nothing","arguments":` + string(encodedArgs) + `}}]}}]}`
				waitRequested := make(chan struct{})
				var requests int
				client := &http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					var request struct {
						Tools    []struct{ Function tools.Definition }
						Messages []message
					}
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
						return nil, io.ErrUnexpectedEOF
					}
					if assert.Len(t, request.Tools, 4) {
						assert.Equal(t, "query_shell", request.Tools[0].Function.Name)
						assert.Equal(t, "do_nothing", request.Tools[1].Function.Name)
						assert.Equal(t, "wait_for", request.Tools[2].Function.Name)
						assert.Equal(t, "manage_ticker", request.Tools[3].Function.Name)
					}
					requests++
					var body string
					switch requests {
					case 1:
						body = silentCall
						if scenario.waitForFollowUp {
							close(waitRequested)
							body = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_wait","type":"function","function":{"name":"wait_for","arguments":"{}"}}]}}]}`
						}
					case 2:
						if scenario.waitForFollowUp {
							assert.Contains(t, request.Messages, message{Role: "tool", Content: `{"reason":"follow_up"}`})
							if assert.NotEmpty(t, request.Messages) {
								assert.Equal(t, message{Role: "user", Content: followUp}, request.Messages[len(request.Messages)-1])
							}
							body = silentCall
							break
						}
						if !assert.True(t, scenario.invalid, "unexpected second model request") {
							return nil, io.ErrUnexpectedEOF
						}
						if assert.NotEmpty(t, request.Messages) {
							result := request.Messages[len(request.Messages)-1]
							assert.Equal(t, "tool", result.Role)
							assert.JSONEq(t, `{"error":"reason must be a nonblank string"}`, result.Content)
						}
						body = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic answer"}}]}`
					default:
						assert.Fail(t, "unexpected extra model request")
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}
				provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "synthetic", "fixture", client)
				require.NoError(t, err)

				created := make(chan struct{}, 1)
				var creates, patches, posts []string
				api := lark.NewClient("cli_silentfixture", "fake-value",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						var body map[string]string
						var response string
						switch req.URL.Path {
						case "/open-apis/auth/v3/tenant_access_token/internal":
							response = `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
						case "/open-apis/im/v1/messages/om_silentcard":
							assert.Equal(t, http.MethodPatch, req.Method)
							assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
							patches = append(patches, body["content"])
							response = `{"code":0}`
						case "/open-apis/im/v1/messages":
							assert.Equal(t, http.MethodPost, req.Method)
							assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
							assert.NoError(t, json.NewDecoder(req.Body).Decode(&body))
							assert.Equal(t, chat, body["receive_id"])
							assert.NotContains(t, body, "reply_in_thread")
							if body["msg_type"] == "interactive" {
								if scenario.overflow && strings.Contains(body["content"], "🧠") {
									time.Sleep(2500 * time.Millisecond)
								}
								creates = append(creates, body["content"])
								select {
								case created <- struct{}{}:
								default:
								}
								id := "om_silentcard"
								if len(creates) > 1 {
									id = "om_followcard"
								}
								data, _ := json.Marshal(map[string]string{"message_id": id, "chat_id": chat})
								response = `{"code":0,"data":` + string(data) + `}`
								break
							}
							assert.Equal(t, "post", body["msg_type"])
							posts = append(posts, body["content"])
							response = `{"code":0,"data":{"message_id":"om_answer"}}`
						default:
							assert.Fail(t, "unexpected Feishu request", req.URL.Path)
							return nil, io.ErrUnexpectedEOF
						}
						return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)),
							Header: http.Header{"Content-Type": {"application/json"}}}, nil
					})))
				b := bot{
					cfg: cfg, storage: testChannels(t), logger: zap.NewNop(),
					cards: newProgressCards(api), reply: func(ctx context.Context, in incoming, content string) error {
						assert.Equal(t, source, in.id)
						return sendPost(ctx, api, in, content)
					},
					notice: func(context.Context, incoming, string) error {
						assert.Fail(t, "unexpected turn error notice")
						return nil
					},
					model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
						if scenario.overflow {
							conversation.ReportReasoningSummary(ctx, strings.Repeat("甲", 9_999)+"TAIL_MARKER")
						}
						if scenario.fullCard {
							budget := turnprogress.MaxUTF16 - turnprogress.TimestampWidth - turnprogress.UTF16Units("🧠 ")
							const first, last = "FIRST_MARKER", "LAST_MARKER"
							conversation.ReportReasoningSummary(ctx, first+strings.Repeat("a", budget-len(first)-len(last))+last)
						}
						if scenario.earlier {
							conversation.ReportReasoningSummary(ctx, "working")
							select {
							case <-created:
							case <-ctx.Done():
								return "", ctx.Err()
							}
						}
						return provider.Complete(ctx, messages)
					}),
				}
				if scenario.noCards {
					b.cards = nil
				}
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				q := newInbox(ctx, cfg, b.turn)
				defer q.close()
				submit := b.receiver(q)
				require.NoError(t, submit(ctx, event))
				if scenario.waitForFollowUp {
					receive(t, waitRequested)
					synctest.Wait()
					require.Equal(t, 1, requests)
					require.Len(t, creates, 1)
					require.Empty(t, posts)
					next := fixtureEvent(t)
					next.Event.Message.ChatId = new(chat)
					next.Event.Message.MessageId = new("om_follow")
					content, err := json.Marshal(map[string]string{"text": followUp})
					require.NoError(t, err)
					next.Event.Message.Content = new(string(content))
					require.NoError(t, submit(ctx, next))
					q.workers.Wait()
					// A redelivery of the consumed message must not open another turn.
					require.NoError(t, submit(ctx, next))
				}
				q.workers.Wait()

				switch {
				case scenario.unauthorized:
					assert.Zero(t, requests)
				case scenario.invalid:
					assert.Equal(t, 2, requests)
					require.Len(t, posts, 1)
					assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic answer"}]]}}`, posts[0])
				case scenario.waitForFollowUp:
					require.Equal(t, 2, requests)
					in, ok := accept(cfg, event)
					require.True(t, ok)
					bound := bindFeishuFixture(t, b.storage, scopeFor(cfg, in))
					turns, err := bound.History.OldestTurns(ctx, bound.Key, 0, math.MaxInt64, 10)
					require.NoError(t, err)
					require.Len(t, turns, 1)
					assert.Equal(t, in.text+"\n\n"+followUp, turns[0].User)
					assert.Empty(t, turns[0].Assistant)
					require.Len(t, turns[0].ToolRounds, 2)
					require.Len(t, turns[0].ToolRounds[0].Calls, 1)
					require.Len(t, turns[0].ToolRounds[1].Calls, 1)
					assert.JSONEq(t, `{"reason":"follow_up"}`, turns[0].ToolRounds[0].Calls[0].HistoryResult())
					assert.JSONEq(t, `{"status":"handled"}`, turns[0].ToolRounds[1].Calls[0].HistoryResult())
				default:
					assert.Equal(t, 1, requests)
				}
				if !scenario.invalid {
					assert.Empty(t, posts)
				}
				if scenario.invalid || scenario.unauthorized || scenario.noCards {
					assert.Empty(t, creates)
					assert.Empty(t, patches)
					return
				}

				checkCard := func(card, want string) {
					t.Helper()
					markdown, ok := checkProgressCardBody(t, card)
					require.True(t, ok)
					assert.Equal(t, want, markdown)
				}
				terminal := " 💤 **Already done** <ready> No action"
				switch {
				case scenario.fullCard:
					require.Len(t, creates, 2)
					assert.Empty(t, patches)
					markdown, ok := checkProgressCardBody(t, creates[0])
					require.True(t, ok)
					assert.True(t, strings.HasPrefix(markdown, "`08:00:00` 🧠 FIRST_MARKER"))
					assert.True(t, strings.HasSuffix(markdown, "LAST_MARKER"))
					assert.NotContains(t, markdown, "💤")
					checkCard(creates[1], "`08:00:00`"+terminal)
				case scenario.overflow:
					require.Len(t, creates, 3)
					assert.Empty(t, patches)
					for _, card := range creates[:2] {
						assert.Contains(t, card, "🧠")
						assert.NotContains(t, card, "💤")
						assert.NotContains(t, card, "TAIL_MARKER")
					}
					checkCard(creates[2], "`08:00:00`"+terminal)
				case scenario.waitForFollowUp:
					require.Len(t, creates, 2)
					require.Len(t, patches, 1)
					checkCard(creates[0], "`08:00:00` 🧠 working")
					checkCard(patches[0], "`08:00:00` 🧠 working\n`08:00:01` ⏳ 等待 1分")
					checkCard(creates[1], "`08:00:01` ↪️ 已接入补充\n`08:00:01`"+terminal)
				case scenario.earlier:
					require.Len(t, creates, 1)
					require.Len(t, patches, 1)
					checkCard(creates[0], "`08:00:00` 🧠 working")
					checkCard(patches[0], "`08:00:00` 🧠 working\n`08:00:01`"+terminal)
				default:
					require.Len(t, creates, 1)
					checkCard(creates[0], "`08:00:00`"+terminal)
					assert.Empty(t, patches)
				}
			})
		})
	}
}

func TestSilentCompletionProgressUTF16Budget(t *testing.T) {
	const timestamp = "08:00:00 "
	prefix := timestamp + "💤 "
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reason := strings.Repeat("a", turnprogress.MaxUTF16-turnprogress.UTF16Units(prefix)-1)
	assert.Equal(t, prefix+reason+"…", turnprogress.Timestamp(at, turnprogress.SilentCompletionLine(reason+"😀")))
}
