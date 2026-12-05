package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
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
	b := bot{cfg: cfg, history: testHistory(t, cfg), imageRoot: filepath.Join(t.TempDir(), "images"), logger: logger, questions: qs,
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
			defs := turnTools.Definitions()
			if !assert.Len(t, defs, 4) {
				return "", errors.New("unexpected tools")
			}
			assert.Equal(t, "query_shell", defs[0].Name)
			assert.Equal(t, "ask_question", defs[1].Name)
			assert.Equal(t, "do_nothing", defs[2].Name)
			assert.Equal(t, "wait_for", defs[3].Name)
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
	edit = receive(t, edits)
	assert.Equal(t, first.id, edit.id)
	assert.Contains(t, edit.content, "✅ Beta")
	assert.Empty(t, cardChoices(t, edit.content))
	next := receive(t, sent)
	require.Equal(t, "om_firstq2", next.id)
	waitQuestion(t, qs, next, 0)
	dispatch(firstClick, false)
	dispatch(actionEvent(next, single["1"]), false)
	dispatch(actionEvent(next, cardChoices(t, next.content)["1"]), true)
	edit = receive(t, edits)
	assert.Equal(t, next.id, edit.id)
	assert.Contains(t, edit.content, "✅ Alpha")
	post = receive(t, posts)
	assert.Equal(t, "om_first", post.id)
	assert.Contains(t, post.content, `first{\"selected\":[2]}{\"selected\":[1]}`)
	inbox.close()
	assert.Empty(t, progress)
}

func TestFeishuQuestionCancellationAndSendFailure(t *testing.T) {
	in := incoming{chat: "oc_group", id: "om_question"}
	spec := tools.TelegramQuestion{Text: "Choose", Mode: tools.QuestionSingle,
		Options: []tools.QuestionOption{{Text: "Alpha"}, {Text: "Beta"}}}
	t.Run("cancellation while waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sent := make(chan testQuestionCard, 1)
		editing := make(chan string, 1)
		qs := newQuestions(fixtureConfig, func(_ context.Context, _ incoming, _ int, content string) (string, error) {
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
	})
	t.Run("send failure", func(t *testing.T) {
		failed := errors.New("synthetic send failure")
		qs := newQuestions(fixtureConfig, func(context.Context, incoming, int, string) (string, error) {
			return "", failed
		}, nil, zap.NewNop())
		_, err := qs.ask(t.Context(), in, 1, spec)
		require.ErrorIs(t, err, failed)
		assert.Empty(t, qs.active)
	})
}
