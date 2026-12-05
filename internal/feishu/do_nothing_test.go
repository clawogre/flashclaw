package feishu

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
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
	}{
		{name: "private creates card"},
		{name: "group creates card", group: true},
		{name: "private updates card", earlier: true},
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
				var requests int
				client := &http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					var request struct {
						Tools    []struct{ Function tools.Definition }
						Messages []struct{ Role, Content string }
					}
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
						return nil, io.ErrUnexpectedEOF
					}
					if assert.Len(t, request.Tools, 1) {
						assert.Equal(t, "do_nothing", request.Tools[0].Function.Name)
					}
					requests++
					var body string
					switch requests {
					case 1:
						body = `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_silent","type":"function","function":{"name":"do_nothing","arguments":` + string(encodedArgs) + `}}]}}]}`
					case 2:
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
						case "/open-apis/im/v1/messages/" + source + "/reply":
							assert.Equal(t, http.MethodPost, req.Method)
							var reply struct {
								Kind    string `json:"msg_type"`
								Content string `json:"content"`
								Thread  *bool  `json:"reply_in_thread"`
							}
							assert.NoError(t, json.NewDecoder(req.Body).Decode(&reply))
							assert.Equal(t, "interactive", reply.Kind)
							if assert.NotNil(t, reply.Thread) {
								assert.False(t, *reply.Thread)
							}
							creates = append(creates, reply.Content)
							select {
							case created <- struct{}{}:
							default:
							}
							data, _ := json.Marshal(map[string]string{"message_id": "om_silentcard", "chat_id": chat})
							response = `{"code":0,"data":` + string(data) + `}`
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
					cfg: cfg, history: testHistory(t, cfg), imageRoot: filepath.Join(t.TempDir(), "images"), logger: zap.NewNop(),
					cards: newProgressCards(api), reply: func(ctx context.Context, in incoming, content string) error {
						assert.Equal(t, source, in.id)
						return sendPost(ctx, api, in, content)
					},
					notice: func(context.Context, incoming, string) error {
						assert.Fail(t, "unexpected turn error notice")
						return nil
					},
					model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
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
				require.NoError(t, b.receiver(q)(ctx, event))
				q.workers.Wait()

				switch {
				case scenario.unauthorized:
					assert.Zero(t, requests)
				case scenario.invalid:
					assert.Equal(t, 2, requests)
					require.Len(t, posts, 1)
					assert.JSONEq(t, `{"zh_cn":{"content":[[{"tag":"md","text":"synthetic answer"}]]}}`, posts[0])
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
					encoded, err := json.Marshal(want)
					require.NoError(t, err)
					assert.JSONEq(t, `{"config":{"update_multi":true},"elements":[{"tag":"div","text":{"tag":"plain_text","content":`+string(encoded)+`}}]}`, card)
				}
				const terminal = "08:00 💤 **Already done** <ready> No action"
				require.Len(t, creates, 1)
				if scenario.earlier {
					checkCard(creates[0], "08:00 🧠 working")
					require.Len(t, patches, 1)
					checkCard(patches[0], "08:00 🧠 working\n"+terminal)
				} else {
					checkCard(creates[0], terminal)
					assert.Empty(t, patches)
				}
			})
		})
	}
}

func TestSilentCompletionProgressUTF16Budget(t *testing.T) {
	const timestamp = "08:00 "
	prefix := timestamp + "💤 "
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reason := strings.Repeat("a", turnprogress.MaxUTF16-turnprogress.UTF16Units(prefix)-1)
	assert.Equal(t, prefix+reason+"…", turnprogress.Timestamp(at, turnprogress.SilentCompletionLine(reason+"😀")))
}
