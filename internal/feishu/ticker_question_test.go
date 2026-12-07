package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single/storetest"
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
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("group=%t", group), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cfg := fixtureConfig
			cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
			store, channels := storetest.Open(t, t.TempDir())
			chat := "oc_private"
			if group {
				chat = "oc_group"
			}
			scope := scopeFor(fixtureConfig, incoming{chat: chat, group: group})
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			native := resolveFixtureScope(t, store, scope)

			type delivery struct {
				testQuestionCard
				uuid string
			}
			cards := make(chan delivery, 4)
			patches := make(chan testQuestionCard, 4)
			results := make(chan tools.TurnResult, 2)
			final := make(chan string, 2)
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
					assert.Equal(t, chat, body["receive_id"])
					assert.Equal(t, "interactive", body["msg_type"])
					turns, err := store.History(req.Context(), native, 0, math.MaxInt64, 1)
					if !assert.NoError(t, err) || !assert.Len(t, turns, 1, "card must be sent after the durable claim") {
						return nil, errors.New("missing timer claim")
					}
					if assert.Len(t, turns[0].Steps, 1) {
						assert.Equal(t, "ticker", turns[0].Steps[0].Source)
					}
					cardID := "om_card"
					key := tickerPostKey(mapping, turns[0].ID)
					first := sha256.Sum256([]byte(fmt.Sprintf("question\x00%s\x00%d", key, 1)))
					second := sha256.Sum256([]byte(fmt.Sprintf("question\x00%s\x00%d", key, 2)))
					switch body["uuid"] {
					case hex.EncodeToString(first[:16]):
					case hex.EncodeToString(second[:16]):
						cardID = "om_nextcard"
					default:
						t.Error("unexpected question idempotency key")
					}
					cards <- delivery{testQuestionCard{chat, cardID, body["content"]}, body["uuid"]}
					return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"message_id":%q,"chat_id":%q}}`, cardID, chat)), nil
				})))
			logger := zap.NewNop()
			qs := newQuestions(fixtureConfig, func(context.Context, incoming, int, string) (string, error) {
				t.Error("timer question used the inbound reply path")
				return "", errors.New("unexpected reply")
			}, func(_ context.Context, id, content string) error {
				patches <- testQuestionCard{id: id, content: content}
				return nil
			}, logger)
			qs.sendTimer = timerQuestionSender(api)
			b := bot{cfg: cfg, storage: channels, logger: logger,
				questions: qs,
				timerPost: func(_ context.Context, chatID, key, content string) error {
					assert.Equal(t, chat, chatID)
					assert.NotContains(t, key, "question")
					final <- content
					return nil
				},
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					defs := tools.ForTurn(ctx, nil).Definitions()
					assert.True(t, slices.ContainsFunc(defs, func(def tools.Definition) bool { return def.Name == "ask_question" }))
					work, release, err := dispatchQuestionModel(ctx)
					if err != nil {
						return "", err
					}
					defer release()
					args := questionArgs
					if group {
						args = `{"question":"Choose","options":["Alpha","Beta"],"mode":"multi"}`
					}
					for _, question := range []string{args, questionArgs} {
						result := tools.ForTurn(work, nil).Execute(work, "ask_question", question)
						results <- result
						if result.Err != nil {
							return "", result.Err
						}
					}
					return "timer answered", nil
				}),
			}
			queue := newInbox(ctx, b.cfg, func(context.Context, incoming) {
				t.Error("a question reply entered the ordinary turn queue")
			})
			defer queue.close()
			queue.questions = qs
			queue.handleTimer = func(ctx context.Context, wake tickerWake) {
				b.timerTurn(ctx, wake)
				close(done)
			}
			require.True(t, queue.tryAdmitTimer(ctx, tickerWake{mapping: mapping}))
			first := receive(t, cards)
			waitQuestion(t, qs, first.testQuestionCard, 0)
			events := dispatcher.NewEventDispatcher("", "").OnP2CardActionTrigger(qs.callback)
			dispatch := func(evt *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
				t.Helper()
				data, err := json.Marshal(evt)
				require.NoError(t, err)
				raw, err := events.Do(ctx, data)
				require.NoError(t, err)
				response, ok := raw.(*callback.CardActionTriggerResponse)
				require.True(t, ok)
				return response
			}
			choice := cardChoices(t, first.content)["2"]
			wrong := actionEvent(first.testQuestionCard, choice)
			wrong.Event.Context.OpenMessageID = "om_wrong"
			require.NotNil(t, dispatch(wrong).Toast)
			click := actionEvent(first.testQuestionCard, choice)
			require.Nil(t, dispatch(click).Toast)
			if group {
				toggle := receive(t, patches)
				assert.Equal(t, first.id, toggle.id)
				assert.Contains(t, toggle.content, "✓ Beta")
				waitQuestion(t, qs, first.testQuestionCard, 1)
				assert.False(t, qs.accept(click))
				unmentioned := questionTextEvent(t, true, chat, "om_unmentioned", first.id, "wrong answer")
				unmentioned.Event.Message.Mentions = nil
				require.NoError(t, b.receiver(queue)(ctx, unmentioned))
				require.NoError(t, b.receiver(queue)(ctx, questionTextEvent(t, true, chat, "om_text", first.id, "literal answer")))
			}
			result := receive(t, results)
			require.NoError(t, result.Err)
			patch := receive(t, patches)
			assert.Equal(t, first.id, patch.id)
			assert.Empty(t, cardChoices(t, patch.content))
			if group {
				assert.Contains(t, patch.content, "已用文字作答")
				assert.JSONEq(t, `{"text":"literal answer"}`, result.Output)
			} else {
				assert.Contains(t, patch.content, "✅ Beta")
				assert.JSONEq(t, `{"selected":[2]}`, result.Output)
			}
			second := receive(t, cards)
			assert.NotEqual(t, first.uuid, second.uuid)
			waitQuestion(t, qs, second.testQuestionCard, 0)
			assert.False(t, qs.accept(click))
			require.True(t, qs.accept(actionEvent(second.testQuestionCard, cardChoices(t, second.content)["1"])))
			result = receive(t, results)
			require.NoError(t, result.Err)
			assert.JSONEq(t, `{"selected":[1]}`, result.Output)
			assert.Equal(t, second.id, receive(t, patches).id)
			assert.Equal(t, richText("timer answered"), receive(t, final))
			receive(t, done)
			queue.close()
			assert.Empty(t, cards)
			assert.Empty(t, final)
			assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
			turns := handoffFixtureTurns(t, store, mapping)
			require.Len(t, turns, 1)
			assert.Equal(t, "timer answered", turns[0].Assistant)
		})
	}
}

func TestFeishuTimerQuestionFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		attempt    bool
		closeCard  bool
		diagnostic bool
	}{
		{name: "before claim"},
		{name: "revoked before send"},
		{name: "revoked during send", attempt: true, closeCard: true},
		{name: "reset while waiting", attempt: true, closeCard: true, diagnostic: true},
		{name: "reset during result patch", attempt: true, closeCard: true, diagnostic: true},
		{name: "expired", attempt: true, closeCard: true},
		{name: "uncertain receipt", attempt: true, diagnostic: true},
		{name: "wrong receipt chat", attempt: true, diagnostic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				cfg := fixtureConfig
				cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
				store, channels := storetest.Open(t, t.TempDir())
				logger := zap.NewNop()
				scope := scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true})
				mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
				fireHandoffFixture(t, store, mapping)
				cards := make(chan testQuestionCard, 4)
				patches := make(chan string, 4)
				posts := make(chan string, 4)
				results := make(chan tools.TurnResult, 1)
				done := make(chan struct{})
				api := lark.NewClient("cli_timerquestionfailure", "synthetic",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
							return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
						}
						assert.Equal(t, http.MethodPost, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						var body map[string]string
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
							return nil, err
						}
						cards <- testQuestionCard{body["receive_id"], "om_card", body["content"]}
						switch tc.name {
						case "revoked during send":
							cfg.GroupChatIDs[0] = "oc_revoked"
						case "uncertain receipt":
							return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
						case "wrong receipt chat":
							return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_card","chat_id":"oc_other"}}`), nil
						}
						return tickerFixtureResponse(`{"code":0,"data":{"message_id":"om_card","chat_id":"oc_group"}}`), nil
					})))
				qs := newQuestions(fixtureConfig, func(context.Context, incoming, int, string) (string, error) {
					t.Error("timer question fell back to an inbound reply")
					return "", errors.New("unexpected reply")
				}, func(ctx context.Context, id, content string) error {
					assert.Equal(t, "om_card", id)
					patches <- content
					if tc.name == "reset during result patch" && strings.Contains(content, "已提交") {
						return fixtureText(t, store, mapping).ResetContext(ctx, mapping.Key)
					}
					return nil
				}, logger)
				qs.sendTimer = timerQuestionSender(api)
				b := bot{cfg: cfg, storage: channels, logger: logger, questions: qs,

					timerPost: func(_ context.Context, chat, key, content string) error {
						assert.Equal(t, scope.ChatID, chat)
						assert.Contains(t, key, "\x00turn_error")
						posts <- content
						return nil
					},
					model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
						encode := func() ([]byte, error) { return []byte("{}"), nil }
						if _, err := conversation.PrepareModelRequest(ctx, func() int { return 1 << 20 }, func([]string) {}, encode, encode); err != nil {
							return "", err
						}
						if tc.name != "before claim" {
							work, release, err := conversation.DispatchModelRequest(ctx)
							if err != nil {
								return "", err
							}
							defer release()
							ctx = work
						}
						if tc.name == "revoked before send" {
							cfg.GroupChatIDs[0] = "oc_revoked"
						}
						result := tools.ForTurn(ctx, nil).Execute(ctx, "ask_question", questionArgs)
						results <- result
						return "", result.Err
					}),
				}
				go func() {
					b.timerTurn(ctx, tickerWake{mapping: mapping})
					close(done)
				}()
				var card testQuestionCard
				if tc.attempt {
					card = receive(t, cards)
				}
				switch tc.name {
				case "reset while waiting":
					waitQuestion(t, qs, card, 0)
					require.NoError(t, fixtureText(t, store, mapping).ResetContext(ctx, mapping.Key))
				case "reset during result patch":
					waitQuestion(t, qs, card, 0)
					require.True(t, qs.accept(actionEvent(card, cardChoices(t, card.content)["1"])))
				case "expired":
					waitQuestion(t, qs, card, 0)
					<-ctx.Done()
					assert.False(t, qs.accept(actionEvent(card, cardChoices(t, card.content)["1"])))
				}

				result := receive(t, results)
				receive(t, done)
				require.Error(t, result.Err)
				assert.NotContains(t, result.Output, "selected")
				assert.NotContains(t, result.Output, `"text"`)
				if tc.name == "expired" {
					assert.ErrorIs(t, result.Err, context.DeadlineExceeded)
				}
				if tc.attempt {
					assert.False(t, qs.accept(actionEvent(card, cardChoices(t, card.content)["1"])))
				}
				if tc.name == "uncertain receipt" {
					b.timerTurn(ctx, tickerWake{mapping: mapping})
				}
				assert.Empty(t, cards, "the question card create must occur at most once")
				if tc.name == "reset during result patch" {
					assert.Contains(t, receive(t, patches), "已提交")
				}
				if tc.closeCard {
					assert.Contains(t, receive(t, patches), "提问已取消")
				}
				assert.Empty(t, patches)
				if tc.diagnostic {
					assert.Contains(t, receive(t, posts), "排障编号")
				}
				assert.Empty(t, posts)
				if tc.name == "before claim" {
					assert.ErrorIs(t, result.Err, errTimerQuestionUnavailable)
					assert.Len(t, readTickerFixtureEvents(t, store, mapping), 1)
					assert.Empty(t, handoffFixtureTurns(t, store, mapping))
				} else {
					assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
				}
			})
		})
	}
}
