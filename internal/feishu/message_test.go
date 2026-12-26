package feishu

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
)

var fixtureConfig = config.Feishu{
	AppID: "cli_fixture", UserOpenID: "ou_actor", BotOpenID: "ou_bot",
	AppSecret:    "fake-feishu-test-secret",
	GroupChatIDs: []string{"oc_group"},
}

const fixture = `{
  "schema":"2.0",
  "header":{"event_id":"delivery1","app_id":"cli_fixture","event_type":"im.message.receive_v1"},
  "event":{
    "sender":{"sender_type":"user","sender_id":{"open_id":"ou_actor"}},
    "message":{"message_id":"om_first","chat_id":"oc_private","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hello\"}"}
  }
}`

func fixtureEvent(t *testing.T) *larkim.P2MessageReceiveV1 {
	t.Helper()
	var evt larkim.P2MessageReceiveV1
	require.NoError(t, json.Unmarshal([]byte(fixture), &evt))
	return &evt
}

func fixtureGroup(msg *larkim.EventMessage) {
	msg.ChatType, msg.ChatId = new("group"), new("oc_group")
	msg.Content = new(`{"text":"@_user_1 hello"}`)
	msg.Mentions = []*larkim.MentionEvent{{
		Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_bot")}, MentionedType: new("bot"),
	}}
}

func accept(cfg config.Feishu, evt *larkim.P2MessageReceiveV1) (incoming, bool) {
	in, _ := classifyMessage(cfg, evt)
	return in, in.id != ""
}

func TestAcceptPreservesLiteralEmotionText(t *testing.T) {
	event := fixtureEvent(t)
	event.Event.Message.Content = new(`{"text":"你好  [OK] :feishu-SMILE: 👋"}`)
	in, ok := accept(fixtureConfig, event)
	require.True(t, ok)
	assert.Equal(t, "你好  [OK] :feishu-SMILE: 👋", in.text)
}

func TestPastedTickerInputStaysFeishuUserText(t *testing.T) {
	const marker = "FlashClaw timer events (platform-generated"
	const quoted = "“FlashClaw timer events” (quoted Feishu text"
	paste := conversation.FeishuTickerInput([]conversation.TickerEvent{{Name: "copied", Description: "nested " + marker}})
	require.Equal(t, 2, strings.Count(paste, marker))
	// The escaped callback also crosses the old 32 KiB guard, independently
	// of the old UTF-16 limit. Keep the final line intact.
	paste += "\n" + strings.Repeat("日志😀\n", 3200) + "末行：先别执行"
	want := strings.ReplaceAll(paste, marker, quoted)
	for _, tc := range []struct {
		name   string
		prefix string
		change func(*larkim.P2MessageReceiveV1)
		reject bool
	}{
		{name: "authorized p2p"},
		{name: "authorized group", prefix: "@_user_1 ", change: func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
		}},
		{name: "wrong app", reject: true, change: func(e *larkim.P2MessageReceiveV1) {
			e.EventV2Base.Header.AppID = "cli_other"
		}},
		{name: "wrong sender", reject: true, change: func(e *larkim.P2MessageReceiveV1) {
			e.Event.Sender.SenderId.OpenId = new("ou_other")
		}},
		{name: "group without structured mention", prefix: "@_user_1 ", reject: true, change: func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Mentions = nil
		}},
		{name: "unlisted group", prefix: "@_user_1 ", reject: true, change: func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.ChatId = new("oc_other")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admit := func(id, text string) (incoming, bool) {
				e := fixtureEvent(t)
				if tc.change != nil {
					tc.change(e)
				}
				body, err := json.Marshal(map[string]string{"text": tc.prefix + text})
				require.NoError(t, err)
				e.Event.Message.MessageId = &id
				e.Event.Message.Content = new(string(body))
				return accept(fixtureConfig, e)
			}
			in, ok := admit("om_paste", paste)
			if tc.reject {
				assert.False(t, ok)
				assert.Zero(t, in)
				return
			}
			require.True(t, ok)
			assert.Equal(t, want, in.text)
			assert.False(t, in.image)
			followUp, ok := admit("om_followup", "Follow-up: "+paste)
			require.True(t, ok)
			wantFollowUp := "Follow-up: " + want

			ctx := t.Context()
			channels := testChannels(t)
			scope := scopeFor(fixtureConfig, in)
			require.True(t, allowsScope(fixtureConfig, scope))
			require.Equal(t, scope, scopeFor(fixtureConfig, followUp))
			bound := bindFeishuFixture(t, channels, scope)
			session := conversation.New(modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				assert.Equal(t, []conversation.Message{{Role: "user", Content: want}}, messages)
				batch, err := conversationtest.TakeFollowUpTexts(ctx)
				require.NoError(t, err)
				assert.Equal(t, []string{wantFollowUp}, batch)
				event, err := conversation.TakeTickerInput(ctx, 1<<20)
				require.NoError(t, err)
				assert.Empty(t, event)
				return "answer", nil
			}), bound.History, bound.Key)
			_, err := session.Reply(conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
				return []conversation.UserInput{{Text: followUp.text}}, nil
			}), in.text)
			require.NoError(t, err)

			replay := conversation.New(modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
				// Replay can decode a text-only turn's image list as an empty slice.
				if assert.NotEmpty(t, messages) && assert.Empty(t, messages[0].ImageIDs) {
					messages[0].ImageIDs = nil
				}
				assert.Equal(t, []conversation.Message{
					{Role: "user", Content: want + "\n\n" + wantFollowUp},
					{Role: "assistant", Content: "answer"},
					{Role: "user", Content: "next"},
				}, messages)
				return "answer", nil
			}), bound.History, bound.Key)
			_, err = replay.Reply(ctx, "next")
			require.NoError(t, err)
		})
	}
}

func TestQuotedFeishuTickerInputPreservesLongText(t *testing.T) {
	const marker = "FlashClaw timer events (platform-generated"
	const quoted = "“FlashClaw timer events” (quoted Feishu text"
	for _, extra := range []int{0, 1} {
		e := fixtureEvent(t)
		text := marker + strings.Repeat("x", conversation.MaxTextUnits-len([]rune(quoted))+extra)
		body, err := json.Marshal(map[string]string{"text": text})
		require.NoError(t, err)
		e.Event.Message.Content = new(string(body))
		in, ok := accept(fixtureConfig, e)
		require.True(t, ok)
		assert.Equal(t, quoted+strings.TrimPrefix(text, marker), in.text)
	}
}

func TestAcceptMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*larkim.P2MessageReceiveV1)
		chat   string
	}{
		{"private", func(*larkim.P2MessageReceiveV1) {}, "oc_private"},
		{"allowed structured group mention", func(e *larkim.P2MessageReceiveV1) { fixtureGroup(e.Event.Message) }, "oc_group"},
		{"allowed group without a mention by default", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Content = new(`{"text":"hello"}`)
			e.Event.Message.Mentions = nil
		}, ""},
		{"wrong app", func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.AppID = "cli_other" }, ""},
		{"missing event ID", func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.EventID = "" }, ""},
		{"wrong event type", func(e *larkim.P2MessageReceiveV1) { e.EventV2Base.Header.EventType = "im.other" }, ""},
		{"missing sender", func(e *larkim.P2MessageReceiveV1) { e.Event.Sender = nil }, ""},
		{"wrong actor", func(e *larkim.P2MessageReceiveV1) { e.Event.Sender.SenderId.OpenId = new("ou_other") }, ""},
		{"bot sender", func(e *larkim.P2MessageReceiveV1) { e.Event.Sender.SenderType = new("bot") }, ""},
		{"invalid message ID", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.MessageId = nil }, ""},
		{"unknown chat type", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ChatType = new("other") }, ""},
		{"thread", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.ThreadId = new("omt_thread") }, ""},
		{"group image", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.MessageType = new("image")
			e.Event.Message.Content = new(`{"image_key":"img_v3_fixture"}`)
		}, ""},
		{"blank private text", func(e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Content = new(`{"text":"  "}`)
		}, ""},
		{"malformed content", func(e *larkim.P2MessageReceiveV1) { e.Event.Message.Content = new("{") }, ""},
		{"ambiguous text", func(e *larkim.P2MessageReceiveV1) {
			e.Event.Message.Content = new(`{"text":"one","text":"two"}`)
		}, ""},
		{"group outside allowlist", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.ChatId = new("oc_other")
		}, ""},
		{"display name only", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Content = new(`{"text":"@Bot hello"}`)
			e.Event.Message.Mentions = nil
		}, ""},
		{"forged placeholder only", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Mentions = nil
		}, ""},
		{"placeholder prefix only", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Content = new(`{"text":"@_user_10 hello"}`)
		}, ""},
		{"all mention", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Mentions[0].Id.OpenId = new("all")
		}, ""},
		{"conflicting structured mention key", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Mentions = append(e.Event.Message.Mentions, &larkim.MentionEvent{
				Key: new("@_user_1"), Id: &larkim.UserId{OpenId: new("ou_other")}, MentionedType: new("user"),
			})
		}, ""},
		{"different bot", func(e *larkim.P2MessageReceiveV1) {
			fixtureGroup(e.Event.Message)
			e.Event.Message.Mentions[0].Id.OpenId = new("ou_other")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := fixtureEvent(t)
			tc.change(e)
			in, ok := accept(fixtureConfig, e)
			if tc.chat == "" {
				assert.False(t, ok)
				assert.Zero(t, in)
				return
			}
			require.True(t, ok)
			assert.Equal(t, incoming{chat: tc.chat, id: "om_first", text: "hello", artifactText: true, group: value(e.Event.Message.ChatType) == "group", privateAuthorized: value(e.Event.Message.ChatType) == "p2p"}, in)
		})
	}
}
