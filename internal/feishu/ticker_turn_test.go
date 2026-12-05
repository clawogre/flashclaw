package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
)

func TestFeishuTickerSetFireAndPost(t *testing.T) {
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			store, reader := openTickerFixture(t)
			imageRoot := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := timers.WithScheduler(t.Context(), time.Now(), zap.NewNop())
				defer stop()
				evt := fixtureEvent(t)
				if kind == "group" {
					fixtureGroup(evt.Event.Message)
				}
				in, ok := accept(fixtureConfig, evt)
				require.True(t, ok)
				scope := scopeFor(fixtureConfig, in)
				key, err := store.ResolveFeishuKey(ctx, scope)
				require.NoError(t, err)
				mapping := sqlite.FeishuMapping{Key: key, Scope: scope}
				other := scope
				other.ChatID = "oc_other"
				otherKey, err := store.ResolveFeishuKey(ctx, other)
				require.NoError(t, err)

				var requests, reactions int
				var post map[string]string
				var postAttempts int
				api := lark.NewClient("cli_tickerfixture", "synthetic",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
							return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
						}
						postAttempts++
						assert.Equal(t, "/open-apis/im/v1/messages", req.URL.Path)
						assert.Equal(t, "chat_id", req.URL.Query().Get("receive_id_type"))
						assert.NoError(t, json.NewDecoder(req.Body).Decode(&post))
						// The server may have delivered the Post despite a missing receipt.
						return tickerFixtureResponse(`{"code":0,"data":{}}`), nil
					})))
				provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "synthetic", "Fixture prompt", &http.Client{
					Transport: skillTransport(func(req *http.Request) (*http.Response, error) {
						requests++
						var wire struct {
							Messages []conversation.Message
							Tools    []struct{ Function tools.Definition }
						}
						if err := json.NewDecoder(req.Body).Decode(&wire); err != nil {
							return nil, err
						}
						names := make([]string, 0, len(wire.Tools))
						for _, tool := range wire.Tools {
							names = append(names, tool.Function.Name)
						}
						assert.Contains(t, names, "manage_ticker")
						if !assert.NotEmpty(t, wire.Messages) {
							return nil, errors.New("no fixture input")
						}
						last := wire.Messages[len(wire.Messages)-1]
						switch requests {
						case 1:
							assert.Equal(t, in.text, last.Content)
							return tickerFixtureResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"set","type":"function","function":{"name":"manage_ticker","arguments":"{\"action\":\"set\",\"name\":\"reminder\",\"interval\":\"3m\",\"expires_in\":\"3m\",\"description\":\"synthetic timer task\"}"}}]}}]}`), nil
						case 2:
							assert.Equal(t, "tool", last.Role)
							assert.Contains(t, last.Content, "synthetic timer task")
							return tickerFixtureResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"timer set"}}]}`), nil
						case 3:
							assert.Equal(t, "user", last.Role)
							assert.Contains(t, last.Content, "platform-generated")
							assert.Contains(t, last.Content, "synthetic timer task")
							assert.Contains(t, wire.Messages[1].Content, "synthetic memory")
							assert.Contains(t, names, "wait_for")
							assert.NotContains(t, names, "ask_question")
							return tickerFixtureResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"timer fired"}}]}`), nil
						default:
							return nil, errors.New("unexpected fixture model request")
						}
					}),
				})
				require.NoError(t, err)
				b := bot{cfg: fixtureConfig, history: NewHistory(store, fixtureConfig, zap.NewNop()), imageRoot: imageRoot,
					model: provider, logger: zap.NewNop(), loadMemory: func(context.Context) string { return "synthetic memory" },
					react: func(context.Context, string) { reactions++ },
					reply: func(_ context.Context, target incoming, content string) error {
						assert.Equal(t, in, target)
						assert.Equal(t, richText("timer set"), content)
						return nil
					},
					timerPost: func(ctx context.Context, chat, key, content string) error {
						return createPost(ctx, api, chat, key, content)
					},
				}
				q, shutdown := b.startInbox(ctx)
				defer shutdown()
				require.NoError(t, b.receiver(q)(ctx, evt))
				synctest.Wait()
				schedules, err := store.ListTickers(ctx, key, time.Now())
				require.NoError(t, err)
				require.Len(t, schedules, 1)
				assert.Equal(t, 2, requests)
				assert.Zero(t, postAttempts)

				time.Sleep(time.Until(schedules[0].NextAt) + time.Second)
				synctest.Wait()
				assert.Equal(t, 3, requests)
				assert.Equal(t, 1, reactions)
				assert.Equal(t, 1, postAttempts)
				assert.Equal(t, scope.ChatID, post["receive_id"])
				assert.Equal(t, "post", post["msg_type"])
				assert.Equal(t, richText("timer fired"), post["content"])
				assert.NotEmpty(t, post["uuid"])
				assert.Empty(t, readTickerFixtureEvents(t, reader, mapping))
				turns := handoffFixtureTurns(t, store, mapping)
				require.Len(t, turns, 2)
				assert.Contains(t, turns[0].User, "platform-generated")
				assert.Equal(t, "timer fired", turns[0].Assistant)
				assert.Empty(t, handoffFixtureTurns(t, store, sqlite.FeishuMapping{Key: otherKey, Scope: other}))
				time.Sleep(2 * time.Second)
				synctest.Wait()
				assert.Equal(t, 1, postAttempts)
			})
		})
	}
}

func TestFeishuTimerTurnLeavesUnclaimedEvents(t *testing.T) {
	for _, failure := range []string{"empty", "request budget", "canceled validation", "wrong scope", "revoked group"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			store, reader := openTickerFixture(t)
			history := NewHistory(store, fixtureConfig, zap.NewNop())
			mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true}), tickerHandoffDue)
			wake := tickerWake{mapping: mapping}
			if failure != "empty" {
				fireHandoffFixture(t, store, mapping)
			}
			pending := readTickerFixtureEvents(t, reader, mapping)
			prompt := "fixture"
			switch failure {
			case "request budget":
				prompt = strings.Repeat("x", 1<<20)
			case "wrong scope":
				wake.mapping.Scope.ChatID = "oc_private"
				wake.mapping.Scope.ChatKind = "p2p"
			case "revoked group":
				cfg := fixtureConfig
				cfg.GroupChatIDs = nil
				history = NewHistory(store, cfg, zap.NewNop())
			}
			provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "synthetic", prompt, &http.Client{
				Transport: skillTransport(func(*http.Request) (*http.Response, error) {
					t.Error("unclaimed wake dispatched inference")
					return nil, errors.New("unexpected request")
				}),
			})
			require.NoError(t, err)
			if failure == "canceled validation" {
				bound, err := history.bindTickerWake(ctx, wake)
				require.NoError(t, err)
				require.NotNil(t, bound)
				claimCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				session := conversation.New(provider, store, mapping.Key)
				_, id, err := session.ReplyToTicker(claimCtx, func(ctx context.Context, key conversation.Key, limit int, validate func(string) error) (int64, error) {
					return bound.ClaimTickerTurn(ctx, key, limit, func(input string) error {
						if err := validate(input); err != nil {
							return err
						}
						cancel()
						return ctx.Err()
					})
				})
				require.ErrorIs(t, err, context.Canceled)
				assert.Zero(t, id)
			} else {
				b := bot{cfg: fixtureConfig, history: history, imageRoot: t.TempDir(), model: provider, logger: zap.NewNop()}
				b.timerTurn(ctx, wake)
			}
			assert.Empty(t, handoffFixtureTurns(t, store, mapping))
			assert.Equal(t, pending, readTickerFixtureEvents(t, reader, mapping))
		})
	}
}

func tickerFixtureResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": {"application/json"}}}
}

func TestFeishuWaitingTurnClaimsOnlyHeadTimer(t *testing.T) {
	store, reader := openTickerFixture(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		history := NewHistory(store, fixtureConfig, zap.NewNop())
		first := incoming{chat: "oc_private", id: "om_first", text: "first", privateAuthorized: true}
		next := incoming{chat: first.chat, id: "om_next", text: "next", privateAuthorized: true}
		scope := scopeFor(fixtureConfig, first)
		mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
		fireHandoffFixture(t, store, mapping)

		bound, err := history.bindTickerWake(ctx, tickerWake{mapping: mapping})
		require.NoError(t, err)
		require.NotNil(t, bound)
		var order []string
		q := newInbox(ctx, fixtureConfig, func(ctx context.Context, in incoming) {
			order = append(order, in.text)
			if in != first {
				return
			}
			ctx = ctx.(queuedTurnContext).withTimerWait(ctx, scope, bound, nil)
			provider := modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
				got := tools.ForTurn(ctx, nil).Execute(ctx, "wait_for", `{"seconds":10}`)
				assert.JSONEq(t, `{"reason":"ticker"}`, got.Output)
				input, err := conversation.TakeTickerInput(ctx, 1)
				assert.NoError(t, err)
				assert.Empty(t, input)
				input, err = conversation.TakeTickerInput(ctx, 1<<20)
				assert.NoError(t, err)
				assert.Contains(t, input, "platform-generated")
				texts, err := conversation.TakeFollowUps(ctx)
				assert.NoError(t, err)
				assert.Empty(t, texts)
				return "finished", nil
			})
			_, err := conversation.New(provider, store, mapping.Key).Reply(ctx, in.text)
			assert.NoError(t, err)
		})
		defer q.close()
		q.handleTimer = func(ctx context.Context, wake tickerWake) {
			order = append(order, "wake")
			bound, err := history.bindTickerWake(ctx, wake)
			assert.NoError(t, err)
			assert.Nil(t, bound)
		}

		require.NoError(t, q.submit(ctx, first))
		synctest.Wait()
		require.True(t, q.tryAdmitTimer(ctx, tickerWake{mapping: mapping}))
		require.NoError(t, q.submit(ctx, next))
		synctest.Wait()
		assert.Equal(t, []string{"first", "wake", "next"}, order)
		assert.Empty(t, readTickerFixtureEvents(t, reader, mapping))
		turns := handoffFixtureTurns(t, store, mapping)
		require.Len(t, turns, 1)
		assert.True(t, strings.HasPrefix(turns[0].User, "first\n\nFlashClaw timer events"))
	})
}
