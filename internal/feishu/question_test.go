package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type questionWireElement struct {
	Tag, Content string
	Text         struct{ Tag, Content string }
	Behaviors    []struct {
		Type  string
		Value map[string]any
	}
}

func questionElements(t *testing.T, content string) []questionWireElement {
	t.Helper()
	var card struct {
		Schema string
		Config struct {
			UpdateMulti bool `json:"update_multi"`
		}
		Body struct{ Elements []questionWireElement }
	}
	require.NoError(t, json.Unmarshal([]byte(content), &card))
	require.Equal(t, "2.0", card.Schema)
	require.True(t, card.Config.UpdateMulti)
	require.NotEmpty(t, card.Body.Elements)
	return card.Body.Elements
}

func questionChoices(t *testing.T, content string) map[string]map[string]any {
	t.Helper()
	choices := make(map[string]map[string]any)
	for _, element := range questionElements(t, content) {
		if element.Tag == "markdown" {
			continue
		}
		require.Equal(t, "button", element.Tag)
		require.Equal(t, "plain_text", element.Text.Tag)
		require.Len(t, element.Behaviors, 1)
		behavior := element.Behaviors[0]
		require.Equal(t, "callback", behavior.Type)
		choice, ok := behavior.Value["choice"].(string)
		require.True(t, ok)
		require.NotEmpty(t, behavior.Value["question"])
		require.NotEmpty(t, behavior.Value["revision"])
		choices[choice] = behavior.Value
	}
	return choices
}

func assertQuestionResult(t *testing.T, content, want string) {
	t.Helper()
	elements := questionElements(t, content)
	require.Len(t, elements, 1)
	assert.Equal(t, "markdown", elements[0].Tag)
	assert.Equal(t, strings.ReplaceAll(want, "\n", "<br />"), elements[0].Content)
	assert.Empty(t, elements[0].Behaviors)
	assert.Empty(t, elements[0].Text.Tag)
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

func TestFeishuQuestionMovesLongButtonLabelToPost(t *testing.T) {
	label := "a" + strings.Repeat("\u0301", 100)
	spec := tools.TelegramQuestion{Text: "**Choose**", Mode: tools.QuestionMulti,
		Options: []tools.QuestionOption{{Text: label}, {Text: "Beta"}}}
	var content map[string]struct{ Content [][]outboundPostNode }
	require.NoError(t, json.Unmarshal([]byte(questionPost(spec)), &content))
	assert.Equal(t, [][]outboundPostNode{{{Tag: "md", Text: spec.Text}}, {{Tag: "text", Text: "1. " + label}}}, content["zh_cn"].Content)
	elements := questionElements(t, questionContent(&question{id: "q_fixture", spec: spec}, 1, 1, false))
	require.Len(t, elements, 3)
	assert.Equal(t, "plain_text", elements[0].Text.Tag)
	assert.Equal(t, "✓ 1", elements[0].Text.Content)
}

func TestFeishuQuestionStartsNewTurn(t *testing.T) {
	for _, tc := range []struct {
		name, answer, want, result string
		group                      bool
	}{
		{name: "ordinary during delivery", answer: "ordinary", want: "Beta", result: "1️⃣ ~~Alpha~~\n2️⃣ ~~Beta~~"},
		{name: "quote question body", answer: "body", want: "2", result: "1️⃣ ~~Alpha~~\n2️⃣ ~~Beta~~"},
		{name: "group literal quote during toggle patch", group: true, answer: "quote", want: "2  [OK]\nBeta", result: "1️⃣ ~~Alpha~~\n2️⃣ ~~Beta~~"},
		{name: "single", answer: "single", want: "通过 Feishu 按钮选择了第 2 项。", result: "1️⃣ ~~Alpha~~\n✅ Beta"},
		{name: "group multi", group: true, answer: "multi", want: "通过 Feishu 按钮选择了第 1 项。", result: "✅ Alpha\n2️⃣ ~~Beta~~"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			questionBody := "Choose"
			if tc.answer == "body" {
				questionBody += "\n\n" + strings.Repeat("Synthetic question details. ", 33) + "End of question."
			}
			history := strings.Replace(questionHistory, "Choose", questionBody, 1)
			chat := "oc_private"
			if tc.group {
				chat = "oc_group"
			}
			sent := make(chan testQuestionCard, 2)
			type replyRequest struct{ kind, uuid, content string }
			wire := make(chan replyRequest, 8)
			edits := make(chan testQuestionCard, 8)
			posts := make(chan string, 4)
			requests := make(chan string, 4)
			delivered := make(chan struct{})
			var release sync.Once
			confirm := func() { release.Do(func() { close(delivered) }) }
			patchInFlight := make(chan struct{})
			patchGate := make(chan struct{})
			releasePatch := sync.OnceFunc(func() { close(patchGate) })
			api := lark.NewClient("cli_questionfixture", "fake-value",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"), lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					const messages = "/open-apis/im/v1/messages/"
					if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
						return tickerFixtureResponse(`{"code":0,"tenant_access_token":"synthetic","expire":7200}`), nil
					}
					if req.Method == http.MethodGet {
						assert.Equal(t, "multi", tc.answer, "only the quote after closing the card needs a lookup")
						id := strings.TrimPrefix(req.URL.Path, messages)
						assert.Equal(t, "om_card", id)
						return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"items":[{"message_id":%q,"chat_id":%q,"msg_type":"interactive"}]}}`, id, chat)), nil
					}
					var body struct {
						Kind          string `json:"msg_type"`
						UUID          string `json:"uuid"`
						Content       string `json:"content"`
						ReplyInThread *bool  `json:"reply_in_thread"`
					}
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						return nil, err
					}
					switch {
					case req.Method == http.MethodPost && req.URL.Path == messages+"om_start/reply":
						assert.Equal(t, new(false), body.ReplyInThread)
						wire <- replyRequest{body.Kind, body.UUID, body.Content}
						id := "om_body"
						if body.Kind == "interactive" {
							id = "om_card"
							sent <- testQuestionCard{chat, id, body.Content}
							select {
							case <-delivered:
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
						}
						return tickerFixtureResponse(fmt.Sprintf(`{"code":0,"data":{"message_id":%q,"chat_id":%q}}`, id, chat)), nil
					case req.Method == http.MethodPatch && req.URL.Path == messages+"om_card":
						content := body.Content
						if tc.answer == "quote" && strings.Contains(content, `"revision":"1"`) {
							close(patchInFlight)
							select {
							case <-patchGate:
							case <-req.Context().Done():
								return nil, req.Context().Err()
							}
						}
						edits <- testQuestionCard{id: "om_card", content: content}
						return tickerFixtureResponse(`{"code":0}`), nil
					default:
						assert.Fail(t, "unexpected question request", "%s %s", req.Method, req.URL.Path)
						return fixtureResponse(http.StatusBadRequest, `{"code":1}`), nil
					}
				})))
			qs := newQuestions(fixtureConfig, questionSender(api), func(ctx context.Context, id, content string) error {
				return updateCard(ctx, api, id, content)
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
						mode := "single"
						if tc.answer == "multi" || tc.answer == "quote" {
							mode = "multi"
						}
						args, _ := json.Marshal(map[string]any{
							"question": questionBody, "options": []string{"Alpha", "Beta"}, "mode": mode,
						})
						encoded, _ := json.Marshal(string(args))
						return tickerFixtureResponse(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"duplicate prose","tool_calls":[
       {"id":"ask","type":"function","function":{"name":"ask_question","arguments":` + string(encoded) + `}}
      ]}}]}`), nil
					}
					if len(request.Messages) == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					last := request.Messages[len(request.Messages)-1]
					assert.Equal(t, "user", last.Role)
					if calls == 2 {
						assert.Contains(t, request.Messages, struct{ Role, Content string }{"assistant", history})
						assert.Equal(t, tc.want, last.Content)
					}
					requests <- last.Content
					return tickerFixtureResponse(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic response"}}]}`), nil
				})})
			require.NoError(t, err)
			b := bot{cfg: fixtureConfig, storage: testChannels(t), model: provider, questions: qs, logger: zap.NewNop(),
				reply: func(_ context.Context, _ incoming, content string) error { posts <- content; return nil }}
			if tc.group {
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
			post, buttons := receive(t, wire), receive(t, wire)
			assert.Equal(t, "post", post.kind)
			assert.JSONEq(t, richText(questionBody), post.content)
			assert.Equal(t, "interactive", buttons.kind)
			assert.NotEqual(t, post.uuid, buttons.uuid)
			assert.Equal(t, card.content, buttons.content)
			elements := questionElements(t, buttons.content)
			labels := []string{"Alpha", "Beta"}
			if tc.answer == "quote" || tc.answer == "multi" {
				labels = append(labels, "提交")
			}
			require.Len(t, elements, len(labels))
			for i, label := range labels {
				assert.Equal(t, label, elements[i].Text.Content)
			}
			choices := questionChoices(t, card.content)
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
				submit("om_answer", card.id, "  "+tc.want+"  ")
				submit("om_answer", card.id, "  "+tc.want+"  ")
				assert.Empty(t, requests)
				releasePatch()
				assert.Contains(t, receive(t, edits).content, "✓ Beta")
			case "body":
				submit("om_answer", "om_body", tc.want)
			case "single":
				accepted := make(chan bool, 2)
				for range 2 {
					go func() { accepted <- qs.accept(t.Context(), q, click) }()
				}
				assert.NotEqual(t, receive(t, accepted), receive(t, accepted))
			case "multi":
				require.NotNil(t, dispatch(actionEvent(card, choices["submit"])).Toast)
				for _, step := range []struct{ action, label string }{{"2", "✓ Beta"}, {"1", "✓ Alpha"}, {"2", "✓ Alpha"}} {
					require.Nil(t, dispatch(actionEvent(card, choices[step.action])).Toast)
					edit := receive(t, edits)
					assert.Contains(t, edit.content, step.label)
					choices = questionChoices(t, edit.content)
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
			}
			closed := receive(t, edits)
			assert.Equal(t, card.id, closed.id)
			assertQuestionResult(t, closed.content, tc.result)
			assert.Equal(t, tc.want, receive(t, requests))
			assert.Equal(t, richText("synthetic response"), receive(t, posts))
			require.NotNil(t, dispatch(click).Toast)
			if tc.answer == "single" || tc.answer == "multi" {
				submit("om_stale", card.id, "late")
				assert.Equal(t, "late", receive(t, requests))
				assert.Equal(t, richText("synthetic response"), receive(t, posts))
			}
			require.NoError(t, receiveEvent(t.Context(), questionTextEvent(t, false, "oc_other", "om_cross", card.id, "cross chat")))
			assert.Equal(t, "cross chat", receive(t, requests))
			assert.Equal(t, richText("synthetic response"), receive(t, posts))
			submit("om_probe", "", "probe")
			assert.Equal(t, "probe", receive(t, requests))
			assert.Equal(t, richText("synthetic response"), receive(t, posts))
			q.close()
			assert.Empty(t, posts)
			assert.Empty(t, sent)
			assert.Empty(t, wire)
			assert.Empty(t, edits)
			assert.Empty(t, requests)
		})
	}
}

func TestFeishuAdmittedTextInvalidatesButtonsWhileLaneIsBusy(t *testing.T) {
	q := newInbox(t.Context(), fixtureConfig, func(context.Context, incoming) {})
	defer q.close()
	q.questions = newQuestions(fixtureConfig, nil, nil, zap.NewNop())
	text := incoming{chat: "oc_private", id: "om_reply", text: "ordinary reply", privateAuthorized: true}
	scope := scopeFor(fixtureConfig, text)
	card := &question{id: "question-fixture", message: "om_card", scope: scope, spec: tools.TelegramQuestion{Mode: tools.QuestionSingle, Options: []tools.QuestionOption{{Text: "yes"}, {Text: "no"}}}}
	q.questions.active[scope.ChatID] = card
	q.lanes[scope] = &lane{held: true, arrived: make(chan struct{}, 1)}
	list := text
	list.id = "om_tickers"
	list.command = chatcommands.Tickers
	require.NoError(t, q.submit(t.Context(), list))
	assert.False(t, card.textAdmitted)
	require.NoError(t, q.submit(t.Context(), text))
	_, reason, _ := q.questions.admitClick(t.Context(), q, scope.ChatID, card.message, card.id, "0", "1")
	assert.Equal(t, "input_already_admitted", reason)
	require.Len(t, q.lanes[scope].waiting, 2)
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
	qs := newQuestions(fixtureConfig, func(_ context.Context, _ incoming, n int, _, _ string) (string, error) {
		switch n {
		case 1:
			return "om_firstcard", nil
		case 2:
			return "", fail
		default:
			return "om_nextcard", nil
		}
	}, func(_ context.Context, id, content string) error {
		assert.Empty(t, questionChoices(t, content))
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
	assert.Empty(t, quoted.questionContext)
	assert.Equal(t, card, quoted.nativeReplyID)
}
