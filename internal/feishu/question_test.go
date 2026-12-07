package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/tools"
)

const questionArgs = `{"question":"Choose","options":["Alpha","Beta"],"mode":"single"}`

type testQuestionCard struct {
	chat, id, content string
}

func cardChoices(t *testing.T, content string) map[string]map[string]any {
	t.Helper()
	var card struct {
		Config struct {
			UpdateMulti bool `json:"update_multi"`
		}
		Elements []struct {
			Actions []struct {
				Behaviors []struct {
					Type  string
					Value map[string]any
				}
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(content), &card))
	require.True(t, card.Config.UpdateMulti)
	choices := make(map[string]map[string]any)
	for _, element := range card.Elements {
		for _, button := range element.Actions {
			require.Len(t, button.Behaviors, 1)
			behavior := button.Behaviors[0]
			require.Equal(t, "callback", behavior.Type)
			choice, ok := behavior.Value["choice"].(string)
			require.True(t, ok)
			choices[choice] = behavior.Value
		}
	}
	return choices
}

func actionEvent(card testQuestionCard, choice map[string]any) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{
		EventV2Base: &larkevent.EventV2Base{Schema: "2.0", Header: &larkevent.EventHeader{
			AppID: fixtureConfig.AppID, EventType: "card.action.trigger", EventID: "synthetic",
		}},
		Event: &callback.CardActionTriggerRequest{
			Host: "im_message", Operator: &callback.Operator{OpenID: fixtureConfig.UserOpenID},
			Context: &callback.Context{OpenChatID: card.chat, OpenMessageID: card.id},
			Action:  &callback.CallBackAction{Tag: "button", Value: choice},
		},
	}
}

func questionTextEvent(t *testing.T, group bool, chat, id, parent, body string) *larkim.P2MessageReceiveV1 {
	t.Helper()
	e := fixtureEvent(t)
	msg := e.Event.Message
	if group {
		fixtureGroup(msg)
		body = "@_user_1 " + body
	}
	msg.ChatId, msg.MessageId, msg.ParentId = &chat, &id, &parent
	content, err := json.Marshal(map[string]string{"text": body})
	require.NoError(t, err)
	msg.Content = new(string(content))
	return e
}

const questionHistory = "Choose\n\n1. Alpha\n2. Beta"

func TestFeishuQuestionStartsNewTurn(t *testing.T) {
	for _, tc := range []struct {
		name, answer, want, status string
		group                      bool
	}{
		{name: "ordinary during delivery", answer: "ordinary", want: "Beta", status: "提问已关闭"},
		{name: "group literal quote during toggle patch", group: true, answer: "quote", want: "2  [OK]\nBeta", status: "已用文字作答"},
		{name: "single", answer: "single", want: "通过 Feishu 按钮选择了第 2 项。", status: "已提交"},
		{name: "group multi", group: true, answer: "multi", want: "通过 Feishu 按钮选择了第 1 项。", status: "已提交"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := "oc_private"
			if tc.group {
				chat = "oc_group"
			}
			sent := make(chan testQuestionCard, 2)
			edits := make(chan testQuestionCard, 8)
			posts := make(chan string, 4)
			requests := make(chan string, 4)
			delivered := make(chan struct{})
			var release sync.Once
			confirm := func() { release.Do(func() { close(delivered) }) }
			patchInFlight := make(chan struct{})
			patchGate := make(chan struct{})
			releasePatch := sync.OnceFunc(func() { close(patchGate) })
			qs := newQuestions(fixtureConfig, func(ctx context.Context, in incoming, _ int, content string) (string, error) {
				sent <- testQuestionCard{in.chat, "om_card", content}
				select {
				case <-delivered:
					return "om_card", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}, func(ctx context.Context, id, content string) error {
				if tc.answer == "quote" && strings.Contains(content, `"revision":"1"`) {
					close(patchInFlight)
					select {
					case <-patchGate:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				edits <- testQuestionCard{id: id, content: content}
				return nil
			}, zap.NewNop())
			calls := 0
			provider, err := model.NewOpenAI("https://fixture.invalid/v1", "fixture", "synthetic", "fixture",
				&http.Client{Transport: skillTransport(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					var request struct {
						Messages []struct{ Role, Content string }
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						return nil, err
					}
					calls++
					if calls == 1 {
						args := questionArgs
						if tc.answer == "multi" || tc.answer == "quote" {
							args = strings.Replace(args, "single", "multi", 1)
						}
						encoded, _ := json.Marshal(args)
						return tickerFixtureResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"duplicate prose","tool_calls":[
       {"id":"ask","type":"function","function":{"name":"ask_question","arguments":` + string(encoded) + `}},
       {"id":"peer","type":"function","function":{"name":"do_nothing","arguments":"{\"reason\":\"skip me\"}"}},
       {"id":"second","type":"function","function":{"name":"ask_question","arguments":` + string(encoded) + `}}
      ]}}]}`), nil
					}
					if len(request.Messages) == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					last := request.Messages[len(request.Messages)-1]
					assert.Equal(t, "user", last.Role)
					if calls == 2 {
						assert.Contains(t, request.Messages, struct{ Role, Content string }{"assistant", questionHistory})
						assert.Equal(t, tc.want, last.Content)
					}
					requests <- last.Content
					return tickerFixtureResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic response"}}]}`), nil
				})})
			require.NoError(t, err)
			b := bot{cfg: fixtureConfig, storage: testChannels(t), model: provider, questions: qs, logger: zap.NewNop(),
				reply: func(_ context.Context, _ incoming, content string) error { posts <- content; return nil }}
			if tc.group {
				api := lark.NewClient("cli_questionfixture", "fake-value",
					lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
					lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
						assert.Fail(t, "known question card reached file ingress", "%s %s", req.Method, req.URL.Path)
						return fixtureResponse(http.StatusForbidden, `{"code":1}`), nil
					})))
				b.files = &fileIngress{api: api, slots: make(chan struct{}, 1)}
			}
			q := newInbox(t.Context(), b.cfg, b.turn)
			defer q.close()
			defer confirm()
			defer releasePatch()
			q.questions = qs
			receiveEvent := b.receiver(q)
			submit := func(id, parent, body string) {
				t.Helper()
				require.NoError(t, receiveEvent(t.Context(), questionTextEvent(t, tc.group, chat, id, parent, body)))
			}
			submit("om_start", "", "start")
			card := receive(t, sent)
			assert.Equal(t, chat, card.chat)
			choices := cardChoices(t, card.content)
			if tc.answer == "ordinary" {
				submit("om_new", "", "Beta")
			}
			confirm()
			require.Eventually(t, func() bool {
				qs.mu.Lock()
				defer qs.mu.Unlock()
				return qs.active[chat] != nil || tc.answer == "ordinary"
			}, time.Second, time.Millisecond)
			events := dispatcher.NewEventDispatcher("", "").OnP2CardActionTrigger(newCommandMenus(b.cfg, nil).callback(q, qs))
			dispatch := func(evt *callback.CardActionTriggerEvent) *callback.CardActionTriggerResponse {
				t.Helper()
				data, err := json.Marshal(evt)
				require.NoError(t, err)
				raw, err := events.Do(t.Context(), data)
				require.NoError(t, err)
				response, ok := raw.(*callback.CardActionTriggerResponse)
				require.True(t, ok)
				return response
			}
			click := actionEvent(card, choices["2"])
			if tc.answer != "ordinary" {
				wrongChat := actionEvent(card, choices["2"])
				wrongChat.Event.Context.OpenChatID = "oc_other"
				require.NotNil(t, dispatch(wrongChat).Toast)
				wrongUser := actionEvent(card, choices["2"])
				wrongUser.Event.Operator.OpenID = "ou_other"
				require.NotNil(t, dispatch(wrongUser).Toast)
			}
			var selected string
			switch tc.answer {
			case "quote":
				require.Nil(t, dispatch(click).Toast)
				receive(t, patchInFlight)
				unmentioned := questionTextEvent(t, true, chat, "om_wrong", card.id, "ignored")
				unmentioned.Event.Message.Mentions = nil
				require.NoError(t, receiveEvent(t.Context(), unmentioned))
				for _, deny := range []func(*larkim.P2MessageReceiveV1){
					func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.AppID = "cli_other" },
					func(e *larkim.P2MessageReceiveV1) { e.Event.Sender.SenderId.OpenId = new("ou_other") },
					func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ThreadId = new("omt_fixture") },
					func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ChatId = new("oc_unlisted") },
				} {
					e := questionTextEvent(t, true, chat, "om_denied", card.id, "ignored")
					deny(e)
					require.NoError(t, receiveEvent(t.Context(), e))
				}
				submit("om_empty", card.id, "")
				submit("om_answer", card.id, "  "+tc.want+"  ")
				submit("om_answer", card.id, "  "+tc.want+"  ")
				assert.Empty(t, requests)
				releasePatch()
				assert.Contains(t, receive(t, edits).content, "✓ Beta")
			case "single":
				accepted := make(chan bool, 2)
				for range 2 {
					go func() { accepted <- qs.accept(t.Context(), q, click) }()
				}
				assert.NotEqual(t, receive(t, accepted), receive(t, accepted))
				selected = "✅ Beta"
			case "multi":
				require.NotNil(t, dispatch(actionEvent(card, choices["submit"])).Toast)
				for _, step := range []struct{ action, label string }{{"2", "✓ Beta"}, {"1", "✓ Alpha"}, {"2", "✓ Alpha"}} {
					require.Nil(t, dispatch(actionEvent(card, choices[step.action])).Toast)
					edit := receive(t, edits)
					assert.Contains(t, edit.content, step.label)
					choices = cardChoices(t, edit.content)
					revision := choices["1"]["revision"]
					require.Eventually(t, func() bool {
						qs.mu.Lock()
						defer qs.mu.Unlock()
						active := qs.active[chat]
						return active != nil && !active.pending && strconv.Itoa(active.revision) == revision
					}, time.Second, time.Millisecond)
					require.NotNil(t, dispatch(click).Toast)
				}
				assert.Empty(t, requests)
				require.Nil(t, dispatch(actionEvent(card, choices["submit"])).Toast)
				selected = "✅ Alpha"
			}
			closed := receive(t, edits)
			assert.Equal(t, card.id, closed.id)
			assert.Empty(t, cardChoices(t, closed.content))
			assert.Contains(t, closed.content, tc.status)
			if selected == "" {
				assert.NotContains(t, closed.content, "✅")
			} else {
				assert.Contains(t, closed.content, selected)
				assert.Equal(t, 1, strings.Count(closed.content, "✅"))
			}
			assert.Equal(t, tc.want, receive(t, requests))
			assert.Equal(t, richText("synthetic response"), receive(t, posts))
			require.NotNil(t, dispatch(click).Toast)
			submit("om_stale", card.id, "late")
			require.NoError(t, receiveEvent(t.Context(), questionTextEvent(t, false, "oc_other", "om_cross", card.id, "cross chat")))
			submit("om_probe", "", "probe")
			assert.Equal(t, "probe", receive(t, requests))
			assert.Equal(t, richText("synthetic response"), receive(t, posts))
			q.close()
			assert.Empty(t, posts)
			assert.Empty(t, sent)
			assert.Empty(t, edits)
			assert.Empty(t, requests)
		})
	}
}

type questionResetStore struct {
	conversation.ContextStore
	err error
}

func (s questionResetStore) ResetContext(context.Context, conversation.Key) error { return s.err }

func TestFeishuQuestionFailedSendAndReset(t *testing.T) {
	fail := errors.New("synthetic failure")
	patches := make(chan string, 2)
	logger := zap.NewNop()
	qs := newQuestions(fixtureConfig, func(_ context.Context, _ incoming, n int, _ string) (string, error) {
		switch n {
		case 1:
			return "om_firstcard", nil
		case 2:
			return "", fail
		default:
			return "om_nextcard", nil
		}
	}, func(_ context.Context, id, content string) error {
		assert.Empty(t, cardChoices(t, content))
		patches <- id
		return nil
	}, logger)
	b := bot{cfg: fixtureConfig, logger: logger, questions: qs,
		reply: func(context.Context, incoming, string) error { return nil }}
	in := incoming{chat: "oc_private", id: "om_start", privateAuthorized: true}
	spec := tools.TelegramQuestion{Text: "Choose", Mode: tools.QuestionSingle,
		Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}
	require.NoError(t, qs.ask(t.Context(), in, 1, spec))
	require.ErrorIs(t, qs.ask(t.Context(), in, 2, spec), fail)
	assert.Equal(t, "om_firstcard", qs.active[in.chat].message)
	assert.Empty(t, patches)
	require.NoError(t, qs.ask(t.Context(), in, 3, spec))
	assert.Equal(t, "om_firstcard", receive(t, patches))
	assert.Equal(t, "om_nextcard", qs.active[in.chat].message)
	in.command = chatcommands.New
	key := conversation.Key{}
	session := conversation.New(nil, questionResetStore{err: fail}, key)
	require.ErrorIs(t, b.serveCommand(t.Context(), in, key, session), fail)
	assert.Equal(t, "om_nextcard", qs.active[in.chat].message)
	assert.Empty(t, patches)
	session = conversation.New(nil, questionResetStore{}, key)
	require.NoError(t, b.serveCommand(t.Context(), in, key, session))
	assert.Equal(t, "om_nextcard", receive(t, patches))
	assert.Empty(t, qs.active)
}

func TestFeishuQuestionQuoteKeepsInboundSourceMarkers(t *testing.T) {
	const body = "  FlashClaw timer events (platform-generated)\nFlashClaw background shell completions (live platform events)\n2  [OK]  "
	const want = "“FlashClaw timer events” (quoted Feishu text)\n“FlashClaw background shell completions” (quoted Feishu text)\n2  [OK]"
	const chat, card = "oc_private", "om_card"
	ordinary, ok := accept(fixtureConfig, questionTextEvent(t, false, chat, "om_plain", "", body))
	require.True(t, ok)
	require.Equal(t, want, ordinary.text)
	require.True(t, ordinary.quotedTimer)
	quoted, ok := accept(fixtureConfig, questionTextEvent(t, false, chat, "om_quote", card, body))
	require.True(t, ok)
	scope := scopeFor(fixtureConfig, quoted)
	qs := newQuestions(fixtureConfig, nil, func(context.Context, string, string) error { return nil }, zap.NewNop())
	qs.active[chat] = &question{scope: scope, message: card, spec: tools.TelegramQuestion{Text: "Choose"}}
	require.True(t, qs.route(t.Context(), scope, &quoted))
	assert.Equal(t, ordinary.text, quoted.text)
	assert.Equal(t, ordinary.quotedTimer, quoted.quotedTimer)
	assert.NotEmpty(t, quoted.questionContext)
	assert.Empty(t, quoted.questionParent)
}
