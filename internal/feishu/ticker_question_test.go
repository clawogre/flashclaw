package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func dispatchQuestionModel(ctx context.Context) (context.Context, func(), error) {
	encode := func() ([]byte, error) { return []byte("{}"), nil }
	if _, err := conversation.PrepareModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode); err != nil {
		return nil, nil, err
	}
	return conversation.DispatchModelRequest(ctx)
}

func TestFeishuTimerQuestionInOriginChat(t *testing.T) {
	for _, tc := range []struct {
		name, chat, answer string
		group, quote       bool
	}{
		{name: "private bypass", chat: "oc_private", answer: "new topic"},
		{name: "group quote", chat: "oc_group", group: true, quote: true, answer: "literal timer answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig
			store, channels := storetest.Open(t, t.TempDir())
			scope := scopeFor(cfg, incoming{chat: tc.chat, group: tc.group})
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			type delivery struct{ receiveID, msgType, uuid, content string }
			cards := make(chan delivery, 2)
			patches := make(chan string, 2)
			posts := make(chan string, 2)
			timerPosts := make(chan string, 2)
			done := make(chan struct{})
			api := lark.NewClient("cli_timerquestionfixture", "synthetic",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
					}
					assert.Equal(t, http.MethodPost, req.Method)
					assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
					assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
					var body map[string]string
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						return nil, err
					}
					cards <- delivery{body["receive_id"], body["msg_type"], body["uuid"], body["content"]}
					return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"message_id":"om_timer_card","chat_id":%q}}`, tc.chat)), nil
				})))
			qs := newQuestions(cfg, func(context.Context, incoming, int, string) (string, error) {
				t.Error("timer question used the inbound reply path")
				return "", errors.New("unexpected reply")
			}, func(_ context.Context, id, content string) error {
				assert.Equal(t, "om_timer_card", id)
				patches <- content
				return nil
			}, zap.NewNop())
			qs.sendDirect = directQuestionSender(api)
			b := bot{cfg: cfg, storage: channels, logger: zap.NewNop(), questions: qs,
				timerPost: func(_ context.Context, _, _, content string) error { timerPosts <- content; return nil },
				reply:     func(_ context.Context, _ incoming, content string) error { posts <- content; return nil },
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					if len(messages) > 0 && messages[len(messages)-1].Content == tc.answer {
						assert.True(t, slices.ContainsFunc(messages, func(msg conversation.Message) bool {
							return msg.Role == "assistant" && msg.Content == questionHistory
						}))
						return "answer handled", nil
					}
					work, release, err := dispatchQuestionModel(ctx)
					if err != nil {
						return "", err
					}
					defer release()
					turnTools := tools.ForTurn(work, nil)
					assert.True(t, turnTools.IsTerminal("ask_question"))
					result := turnTools.Execute(work, "ask_question", questionArgs)
					if result.Err != nil {
						return "", result.Err
					}
					if !assert.NotNil(t, result.Terminal) {
						return "", errors.New("missing terminal question")
					}
					return result.Terminal.Text, nil
				}),
			}
			q := newInbox(t.Context(), cfg, b.turn)
			defer q.close()
			q.questions = qs
			q.handleTimer = func(ctx context.Context, wake tickerWake) {
				b.timerTurn(ctx, wake)
				close(done)
			}
			require.True(t, q.tryAdmitTimer(t.Context(), tickerWake{mapping: mapping}))
			card := receive(t, cards)
			receive(t, done)
			require.Equal(t, tc.chat, card.receiveID)
			assert.Equal(t, "interactive", card.msgType)
			assert.Len(t, cardChoices(t, card.content), 2)
			assert.Empty(t, timerPosts)
			turns := handoffFixtureTurns(t, store, mapping)
			require.Len(t, turns, 1)
			assert.Equal(t, questionHistory, turns[0].Assistant)
			key := "question\x00" + tickerPostKey(mapping, turns[0].ID) + "\x001"
			hash := sha256.Sum256([]byte(key))
			assert.Equal(t, hex.EncodeToString(hash[:16]), card.uuid)

			parent, status := "", "提问已关闭"
			if tc.quote {
				parent, status = "om_timer_card", "已用文字作答"
			}
			require.NoError(t, b.receiver(q)(t.Context(), questionTextEvent(t, tc.group, tc.chat, "om_answer", parent, tc.answer)))
			patch := receive(t, patches)
			assert.Empty(t, cardChoices(t, patch))
			assert.Contains(t, patch, status)
			assert.Equal(t, richText("answer handled"), receive(t, posts))
			q.close()
			turns = handoffFixtureTurns(t, store, mapping)
			require.Len(t, turns, 2)
			assert.Equal(t, tc.answer, turns[0].User)
			assert.Equal(t, "answer handled", turns[0].Assistant)
			assert.Equal(t, questionHistory, turns[1].Assistant)
			assert.Empty(t, timerPosts)
			assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
		})
	}
}

func TestFeishuTimerQuestionRequiresClaimAndConfirmedReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claim   bool
		receipt string
	}{
		{name: "before claim"},
		{name: "uncertain receipt", claim: true, receipt: `{"code":0,"data":{}}`},
		{name: "wrong receipt chat", claim: true, receipt: `{"code":0,"data":{"message_id":"om_card","chat_id":"oc_other"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, channels := storetest.Open(t, t.TempDir())
			scope := scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true})
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			sends := 0
			api := lark.NewClient("cli_timerquestionfailure", "synthetic",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
					}
					sends++
					return tickerFixtureResponse(tc.receipt), nil
				})))
			qs := newQuestions(fixtureConfig, nil, nil, zap.NewNop())
			qs.sendDirect = directQuestionSender(api)
			var result tools.TurnResult
			var posts []string
			b := bot{cfg: fixtureConfig, storage: channels, questions: qs, logger: zap.NewNop(),
				timerPost: func(_ context.Context, _, key, content string) error {
					assert.Contains(t, key, "\x00turn_error")
					posts = append(posts, content)
					return nil
				},
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					if tc.claim {
						work, release, err := dispatchQuestionModel(ctx)
						if err != nil {
							return "", err
						}
						defer release()
						ctx = work
					}
					result = tools.ForTurn(ctx, nil).Execute(ctx, "ask_question", questionArgs)
					return "", result.Err
				}),
			}
			b.timerTurn(t.Context(), tickerWake{mapping: mapping})
			require.Error(t, result.Err)
			assert.Nil(t, result.Terminal)
			assert.Empty(t, qs.active)
			if tc.claim {
				assert.Equal(t, 1, sends)
				require.Len(t, posts, 1)
				assert.Contains(t, posts[0], "排障编号")
				assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
			} else {
				assert.ErrorIs(t, result.Err, errTimerQuestionUnavailable)
				assert.Zero(t, sends)
				assert.Empty(t, posts)
				assert.Len(t, readTickerFixtureEvents(t, store, mapping), 1)
			}
		})
	}
}
