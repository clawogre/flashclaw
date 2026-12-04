package feishu

import (
	"encoding/json"
	"testing"

	"flashclaw/internal/config"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestAcceptMessage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*larkim.P2MessageReceiveV1)
		chat   string
	}{
		{"private", func(*larkim.P2MessageReceiveV1) {}, "oc_private"},
		{"allowed structured group mention", func(e *larkim.P2MessageReceiveV1) { fixtureGroup(e.Event.Message) }, "oc_group"},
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
			assert.Equal(t, incoming{chat: tc.chat, id: "om_first", text: "hello", group: value(e.Event.Message.ChatType) == "group", privateAuthorized: value(e.Event.Message.ChatType) == "p2p"}, in)
		})
	}
}
