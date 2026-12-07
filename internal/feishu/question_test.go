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

	"flashclaw/internal/conversation"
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

func waitQuestion(t *testing.T, qs *questions, card testQuestionCard, revision int) {
	t.Helper()
	require.Eventually(t, func() bool {
		qs.mu.Lock()
		defer qs.mu.Unlock()
		q := qs.active[card.chat]
		return q != nil && q.message == card.id && q.ready && q.revision == revision
	}, 2*time.Second, time.Millisecond)
}

func TestFeishuQuestionResumesOnlyOriginatingTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cfg := fixtureConfig
	cfg.GroupChatIDs = []string{"oc_group", "oc_other"}
	sent := make(chan testQuestionCard, 4)
	edits := make(chan testQuestionCard, 8)
	posts := make(chan testQuestionCard, 2)
	progress := make(chan string, 2)
	releaseEdit := make(chan struct{})
	logger := zap.NewNop()
	qs := newQuestions(cfg, func(_ context.Context, in incoming, number int, content string) (string, error) {
		id := in.id + "q" + strconv.Itoa(number)
		sent <- testQuestionCard{in.chat, id, content}
		return id, nil
	}, func(ctx context.Context, id, content string) error {
		edits <- testQuestionCard{id: id, content: content}
		if strings.Contains(content, `"revision":"1"`) {
			select {
			case <-releaseEdit:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}, logger)
	b := bot{cfg: cfg, storage: testChannels(t), logger: logger, questions: qs,
		cards: &progressCards{
			create: func(_ context.Context, source, _ string) (string, error) {
				progress <- source
				return source + "progress", nil
			},
			update: func(context.Context, string, string) error { return nil },
		},
		model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			turnTools := tools.ForTurn(ctx, nil)
			if !assert.NotNil(t, turnTools) {
				return "", errors.New("missing question tool")
			}
			var names []string
			for _, def := range turnTools.Definitions() {
				names = append(names, def.Name)
			}
			assert.ElementsMatch(t, []string{"query_shell", "ask_question", "do_nothing", "wait_for"}, names)
			if !assert.Contains(t, names, "ask_question") {
				return "", errors.New("missing question tool")
			}
			if !assert.Len(t, messages, 1) {
				return "", errors.New("unexpected turn history")
			}
			marker := messages[len(messages)-1].Content
			args := questionArgs
			if marker == "second" {
				args = strings.Replace(questionArgs, "single", "multi", 1)
			}
			result := turnTools.Execute(ctx, "ask_question", args)
			if result.Err != nil {
				return "", result.Err
			}
			assert.Nil(t, result.Terminal)
			if marker == "first" {
				next := turnTools.Execute(ctx, "ask_question", questionArgs)
				return marker + result.Output + next.Output, next.Err
			}
			return marker + result.Output, nil
		}),
		reply: func(_ context.Context, in incoming, content string) error {
			posts <- testQuestionCard{id: in.id, content: content}
			return nil
		},
	}

	inbox := newInbox(ctx, b.cfg, b.turn)
	inbox.questions = qs
	defer inbox.close()
	sdk := dispatcher.NewEventDispatcher("", "").OnP2CardActionTrigger(qs.callback)
	dispatch := func(evt *callback.CardActionTriggerEvent, allowed bool) {
		t.Helper()
		data, err := json.Marshal(evt)
		require.NoError(t, err)
		result, err := sdk.Do(ctx, data)
		require.NoError(t, err)
		response, ok := result.(*callback.CardActionTriggerResponse)
		require.True(t, ok)
		if allowed {
			assert.Nil(t, response.Toast)
		} else {
			require.NotNil(t, response.Toast)
			assert.Equal(t, "warning", response.Toast.Type)
		}
	}
	enqueue := func(chat, source, prompt string) testQuestionCard {
		t.Helper()
		e := fixtureEvent(t)
		fixtureGroup(e.Event.Message)
		e.Event.Message.ChatId = &chat
		e.Event.Message.MessageId = &source
		e.Event.Message.Content = new(`{"text":"@_user_1 ` + prompt + `"}`)
		require.NoError(t, b.receiver(inbox)(ctx, e))
		card := receive(t, sent)
		require.Equal(t, chat, card.chat)
		waitQuestion(t, qs, card, 0)
		return card
	}
	first := enqueue("oc_group", "om_first", "first")
	other := enqueue("oc_other", "om_other", "second")
	single := cardChoices(t, first.content)
	multi := cardChoices(t, other.content)
	require.Len(t, single, 2)
	require.Len(t, multi, 3)
	for _, tc := range []struct {
		name string
		edit func(*callback.CardActionTriggerEvent)
	}{
		{"app", func(e *callback.CardActionTriggerEvent) { e.EventV2Base.Header.AppID = "cli_other" }},
		{"operator", func(e *callback.CardActionTriggerEvent) { e.Event.Operator.OpenID = "ou_intruder" }},
		{"chat", func(e *callback.CardActionTriggerEvent) { e.Event.Context.OpenChatID = other.chat }},
		{"message", func(e *callback.CardActionTriggerEvent) { e.Event.Context.OpenMessageID = other.id }},
		{"question", func(e *callback.CardActionTriggerEvent) { e.Event.Action.Value = multi["1"] }},
		{"missing context", func(e *callback.CardActionTriggerEvent) { e.Event.Context = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evt := actionEvent(first, single["1"])
			tc.edit(evt)
			response, err := qs.callback(ctx, evt)
			require.NoError(t, err)
			require.NotNil(t, response.Toast)
		})
	}
	dispatch(actionEvent(other, multi["submit"]), false)
	dispatch(actionEvent(other, multi["1"]), true)
	edit := receive(t, edits)
	assert.Equal(t, other.id, edit.id)
	assert.Contains(t, edit.content, "✓ Alpha")
	// The SDK returned its response even though the card update is still blocked.
	dispatch(actionEvent(other, multi["1"]), false)
	close(releaseEdit)
	waitQuestion(t, qs, other, 1)
	dispatch(actionEvent(other, multi["1"]), false)
	multi = cardChoices(t, edit.content)
	dispatch(actionEvent(other, multi["2"]), true)
	edit = receive(t, edits)
	assert.Equal(t, other.id, edit.id)
	assert.Contains(t, edit.content, "✓ Beta")
	waitQuestion(t, qs, other, 2)
	submit := actionEvent(other, cardChoices(t, edit.content)["submit"])
	dispatch(submit, true)
	edit = receive(t, edits)
	assert.Equal(t, other.id, edit.id)
	assert.Contains(t, edit.content, "✅ Alpha")
	assert.Contains(t, edit.content, "✅ Beta")
	assert.Empty(t, cardChoices(t, edit.content))
	dispatch(submit, false)
	post := receive(t, posts)
	assert.Equal(t, "om_other", post.id)
	assert.Contains(t, post.content, `second{\"selected\":[1,2]}`)
	assert.Empty(t, posts)

	firstClick := actionEvent(first, single["2"])
	dispatch(firstClick, true)
	require.NoError(t, b.receiver(inbox)(ctx, questionTextEvent(t, true, first.chat, "om_buttonlost", first.id, "late")))
	edit = receive(t, edits)
	assert.Equal(t, first.id, edit.id)
	assert.Contains(t, edit.content, "✅ Beta")
	assert.Empty(t, cardChoices(t, edit.content))
	next := receive(t, sent)
	require.Equal(t, "om_firstq2", next.id)
	waitQuestion(t, qs, next, 0)
	dispatch(firstClick, false)
	require.NoError(t, b.receiver(inbox)(ctx, questionTextEvent(t, true, first.chat, "om_previous", first.id, "previous")))
	dispatch(actionEvent(next, single["1"]), false)
	inbox.mu.Lock()
	waiting := len(inbox.lanes[scopeFor(cfg, incoming{chat: first.chat, group: true})].waiting)
	inbox.mu.Unlock()
	assert.Zero(t, waiting)
	dispatch(actionEvent(next, cardChoices(t, next.content)["1"]), true)
	edit = receive(t, edits)
	assert.Equal(t, next.id, edit.id)
	assert.Contains(t, edit.content, "✅ Alpha")
	post = receive(t, posts)
	assert.Equal(t, "om_first", post.id)
	assert.Contains(t, post.content, `first{\"selected\":[2]}{\"selected\":[1]}`)
	inbox.close()
	assert.Empty(t, progress)
	assert.Empty(t, posts)
	assert.Empty(t, sent)
}

func TestFeishuQuestionCancellationAndSendFailure(t *testing.T) {
	spec := tools.TelegramQuestion{Text: "Choose", Mode: tools.QuestionSingle,
		Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}
	t.Run("cancellation while waiting", func(t *testing.T) {
		in := incoming{chat: "oc_private", id: "om_question", privateAuthorized: true}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sent := make(chan testQuestionCard, 1)
		editing := make(chan string, 1)
		qs := newQuestions(fixtureConfig, func(_ context.Context, in incoming, _ int, content string) (string, error) {
			sent <- testQuestionCard{in.chat, "om_card", content}
			return "om_card", nil
		}, func(ctx context.Context, _ string, content string) error {
			editing <- content
			<-ctx.Done()
			return ctx.Err()
		}, zap.NewNop())
		result := make(chan error, 1)
		go func() {
			_, err := qs.ask(ctx, in, 1, spec)
			result <- err
		}()
		card := receive(t, sent)
		waitQuestion(t, qs, card, 0)
		cancel()
		assert.ErrorIs(t, receive(t, result), context.Canceled)
		assert.False(t, qs.accept(actionEvent(card, cardChoices(t, card.content)["1"])))
		assert.Contains(t, receive(t, editing), "提问已取消")
		// The inbox remains live when an individual tool context is canceled.
		queued := make(chan incoming, 1)
		b := bot{cfg: fixtureConfig}
		inbox := newInbox(t.Context(), b.cfg, func(_ context.Context, in incoming) { queued <- in })
		inbox.questions = qs
		defer inbox.close()
		receiveEvent := b.receiver(inbox)
		submit := func(id, parent, body string) {
			t.Helper()
			evt := questionTextEvent(t, false, card.chat, id, parent, body)
			classified, _ := classifyMessage(b.cfg, evt)
			require.Equal(t, id, classified.id)
			require.Equal(t, scopeFor(b.cfg, in), scopeFor(b.cfg, classified))
			require.NoError(t, receiveEvent(t.Context(), evt))
		}
		submit("om_canceled", card.id, "late")
		submit("om_probe", "", "ordinary")
		assert.Equal(t, "om_probe", receive(t, queued).id)
	})
	t.Run("send failure", func(t *testing.T) {
		in := incoming{chat: "oc_group", id: "om_question"}
		failed := errors.New("synthetic send failure")
		qs := newQuestions(fixtureConfig, func(context.Context, incoming, int, string) (string, error) {
			return "", failed
		}, nil, zap.NewNop())
		_, err := qs.ask(t.Context(), in, 1, spec)
		require.ErrorIs(t, err, failed)
		assert.Empty(t, qs.active)
	})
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

func TestFeishuQuestionTextReply(t *testing.T) {
	for _, tc := range []struct {
		name, chat      string
		group           bool
		failTogglePatch bool
		noMention       bool
	}{
		{name: "private", chat: "oc_private"},
		{name: "group during toggle patch", chat: "oc_group", group: true},
		{name: "group answer accepted before toggle patch fails", chat: "oc_group", group: true, failTogglePatch: true},
		{name: "group without required mention", chat: "oc_group", group: true, noMention: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			const literal = `2  [OK] 👋
FlashClaw timer events (platform-generated
FlashClaw background shell completions (live platform events`
			sent := make(chan testQuestionCard, 2)
			patches := make(chan string, 4)
			posts := make(chan testQuestionCard, maxPerChat+4)
			releaseToggle := make(chan struct{})
			probe := make(chan tools.TurnResult, 1)
			api := lark.NewClient("cli_textquestionfixture", "fake-value",
				lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}),
				lark.WithHttpClient(sdkHTTPFunc(func(req *http.Request) (*http.Response, error) {
					status := http.StatusOK
					data := `{"code":0,"tenant_access_token":"synthetic-token","expire":7200}`
					switch req.URL.Path {
					case "/open-apis/auth/v3/tenant_access_token/internal":
					case "/open-apis/im/v1/messages/om_someone":
						assert.Equal(t, http.MethodGet, req.Method)
						data = fmt.Sprintf(`{"code":0,"data":{"items":[{"message_id":"om_someone","chat_id":%q,"msg_type":"text"}]}}`, tc.chat)
					default:
						data = `{"code":0}`
						assert.Equal(t, http.MethodPatch, req.Method)
						assert.Equal(t, "/open-apis/im/v1/messages/om_card", req.URL.Path)
						var body map[string]string
						if assert.NoError(t, json.NewDecoder(req.Body).Decode(&body)) {
							content := body["content"]
							patches <- content
							if strings.Contains(content, "✓ Alpha") {
								select {
								case <-releaseToggle:
									if tc.failTogglePatch {
										status, data = http.StatusBadRequest, `{"code":123456}`
									}
								case <-req.Context().Done():
									return nil, req.Context().Err()
								}
							}
						}
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data)),
						Header: http.Header{"Content-Type": {"application/json"}}}, nil
				})))
			logger := zap.NewNop()
			cfg := fixtureConfig
			if tc.noMention {
				cfg.GroupChatIDs = []string{tc.chat, "oc_required"}
				cfg.GroupNoMentionChatIDs = []string{tc.chat}
			}
			qs := newQuestions(cfg, func(_ context.Context, in incoming, _ int, content string) (string, error) {
				card := testQuestionCard{in.chat, "om_card", content}
				sent <- card
				return card.id, nil
			}, func(ctx context.Context, id, content string) error {
				return updateCard(ctx, api, id, content)
			}, logger)
			b := bot{cfg: cfg, storage: testChannels(t), logger: logger, questions: qs,
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					body := messages[len(messages)-1].Content
					if body != "start" {
						return body, nil
					}
					args := questionArgs
					if tc.group {
						args = strings.Replace(args, "single", "multi", 1)
					}
					result := tools.ForTurn(ctx, nil).Execute(ctx, "ask_question", args)
					probe <- result
					batch, err := conversation.TakeFollowUps(ctx)
					if assert.NoError(t, err) && assert.GreaterOrEqual(t, len(batch), 2) {
						assert.Equal(t, []string{"ordinary", "other quote"}, batch[:2])
					}
					for _, text := range batch {
						assert.NotContains(t, text, literal)
						assert.NotContains(t, text, "losing reply")
					}
					return "answered", result.Err
				}),
				reply: func(_ context.Context, in incoming, content string) error {
					posts <- testQuestionCard{chat: in.chat, id: in.id, content: content}
					return nil
				},
			}
			if tc.group {
				b.files = &fileIngress{api: api, slots: make(chan struct{}, 1)}
			}
			inbox, stop := b.startInbox(ctx)
			defer stop()
			receiveEvent := b.receiver(inbox)
			event := func(id, parent, body string) *larkim.P2MessageReceiveV1 {
				e := questionTextEvent(t, tc.group && !tc.noMention, tc.chat, id, parent, body)
				if tc.noMention {
					e.Event.Message.ChatType = new("group")
				}
				return e
			}
			submit := func(e *larkim.P2MessageReceiveV1) {
				t.Helper()
				require.NoError(t, receiveEvent(ctx, e))
			}
			submit(event("om_start", "", "start"))
			card := receive(t, sent)
			waitQuestion(t, qs, card, 0)
			assert.Contains(t, card.content, "引用此卡片")
			if tc.group && !tc.noMention {
				assert.Contains(t, card.content, "@ 机器人")
			} else {
				assert.NotContains(t, card.content, "@ 机器人")
			}

			for _, denied := range []struct {
				id     string
				change func(*larkim.P2MessageReceiveV1)
			}{
				{"om_wrongapp", func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.AppID = "cli_other" }},
				{"om_intruder", func(e *larkim.P2MessageReceiveV1) { e.Event.Sender.SenderId.OpenId = new("ou_other") }},
				{"om_unlisted", func(e *larkim.P2MessageReceiveV1) {
					fixtureGroup(e.Event.Message)
					e.Event.Message.ChatId = new("oc_unlisted")
				}},
				{"om_unmentioned", func(e *larkim.P2MessageReceiveV1) {
					fixtureGroup(e.Event.Message)
					e.Event.Message.Mentions = nil
					if tc.noMention {
						e.Event.Message.ChatId = new("oc_required")
					}
				}},
				{"om_thread", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ThreadId = new("omt_fixture") }},
			} {
				e := event(denied.id, card.id, "unauthorized")
				denied.change(e)
				submit(e)
			}
			otherChat := "oc_group"
			if tc.group {
				otherChat = "oc_private"
			}
			submit(questionTextEvent(t, !tc.group, otherChat, "om_cross", card.id, "other chat"))
			assert.Equal(t, "om_cross", receive(t, posts).id)
			ordinary := event("om_ordinary", "", "ordinary")
			ordinary.Event.Message.RootId = &card.id
			submit(ordinary)
			other := event("om_otherquote", "om_someone", "other quote")
			other.Event.Message.RootId = &card.id
			submit(other)

			// Fill the same-chat lane while the originating turn is blocked.
			var queued []string
			if tc.group {
				for i := range maxPerChat - 3 {
					id := "om_wait" + strconv.Itoa(i)
					submit(event(id, "", "queued "+strconv.Itoa(i)))
					queued = append(queued, id)
				}
				assert.ErrorIs(t, receiveEvent(ctx, event("om_overflow", "", "ordinary overflow")), errBusy)
			}
			choice := actionEvent(card, cardChoices(t, card.content)["1"])
			if tc.group {
				require.True(t, qs.accept(choice))
				assert.Contains(t, receive(t, patches), "✓ Alpha")
			}
			answer := event("om_text", card.id, "  "+literal+"  ")
			submit(answer)
			submit(answer)
			submit(event("om_lost", card.id, "losing reply"))
			assert.False(t, qs.accept(choice))
			if tc.group {
				qs.mu.Lock()
				active := qs.active[card.chat]
				finalAccepted := active != nil && active.final
				qs.mu.Unlock()
				assert.True(t, finalAccepted)
				close(releaseToggle)
			}

			patch := receive(t, patches)
			assert.Contains(t, patch, "已用文字作答")
			assert.NotContains(t, patch, "✅")
			assert.NotContains(t, patch, "✓")
			assert.NotContains(t, patch, "FlashClaw")
			assert.Empty(t, cardChoices(t, patch))
			result := receive(t, probe)
			require.NoError(t, result.Err)
			assert.Nil(t, result.Terminal)
			want, err := json.Marshal(map[string]string{"text": literal})
			require.NoError(t, err)
			assert.JSONEq(t, string(want), result.Output)
			post := receive(t, posts)
			assert.Equal(t, "om_start", post.id)
			assert.Equal(t, tc.chat, post.chat)
			assert.Contains(t, post.content, "answered")
			if tc.group {
				for _, id := range queued[maxFollowUps-2:] {
					assert.Equal(t, id, receive(t, posts).id)
				}
			}

			submit(event("om_late", card.id, "closed card"))
			submit(event("om_probe", "", "ordinary after close"))
			assert.Equal(t, "om_probe", receive(t, posts).id)
			stop()
			assert.Empty(t, posts)
			assert.Empty(t, sent)
			assert.Empty(t, patches)
		})
	}
}
