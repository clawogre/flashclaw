// Package feishu handles text conversations over the Feishu CN bot connection.
package feishu

import (
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
)

type incoming struct {
	chat              string
	id                string
	text              string
	group             bool
	privateAuthorized bool
}

var (
	chatID       = regexp.MustCompile(`^oc_[A-Za-z0-9]{1,64}$`)
	messageID    = regexp.MustCompile(`^om_[A-Za-z0-9]{1,128}$`)
	mentionToken = regexp.MustCompile(`@_user_[1-9][0-9]*`)
)

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func accept(cfg config.Feishu, evt *larkim.P2MessageReceiveV1) (incoming, bool) {
	if evt == nil || evt.EventV2Base == nil || evt.Schema != "2.0" || evt.EventV2Base.Header == nil ||
		evt.EventV2Base.Header.AppID != cfg.AppID || evt.EventV2Base.Header.EventType != "im.message.receive_v1" ||
		strings.TrimSpace(evt.EventV2Base.Header.EventID) == "" || evt.Event == nil {
		return incoming{}, false
	}
	sender, msg := evt.Event.Sender, evt.Event.Message
	if sender == nil || sender.SenderId == nil || value(sender.SenderType) != "user" ||
		value(sender.SenderId.OpenId) != cfg.UserOpenID || msg == nil ||
		value(msg.MessageType) != "text" || value(msg.ThreadId) != "" {
		return incoming{}, false
	}
	in := incoming{chat: value(msg.ChatId), id: value(msg.MessageId)}
	if !chatID.MatchString(in.chat) || !messageID.MatchString(in.id) {
		return incoming{}, false
	}
	raw := value(msg.Content)
	var body struct {
		Text string `json:"text"`
	}
	if len(raw) > 32<<10 || json.Unmarshal([]byte(raw), &body) != nil {
		return incoming{}, false
	}
	switch value(msg.ChatType) {
	case "p2p":
	case "group":
		in.group = true
		if !slices.Contains(cfg.GroupChatIDs, in.chat) {
			return incoming{}, false
		}
		type identity struct{ openID, kind string }
		mentions := make(map[string]identity, len(msg.Mentions))
		for _, m := range msg.Mentions {
			if m == nil || value(m.Key) == "" {
				continue
			}
			key := value(m.Key)
			who := identity{kind: value(m.MentionedType)}
			if m.Id != nil {
				who.openID = value(m.Id.OpenId)
			}
			if previous, exists := mentions[key]; exists && previous != who {
				return incoming{}, false
			}
			mentions[key] = who
		}
		mentioned := false
		body.Text = mentionToken.ReplaceAllStringFunc(body.Text, func(key string) string {
			who := mentions[key]
			if who.openID == cfg.BotOpenID && (who.kind == "" || who.kind == "bot") {
				mentioned = true
				return ""
			}
			return key
		})
		if !mentioned {
			return incoming{}, false
		}
	default:
		return incoming{}, false
	}
	in.text = strings.TrimSpace(body.Text)
	units := 0
	for _, r := range in.text {
		units += utf16.RuneLen(r)
		if units > conversation.MaxTextUnits {
			return incoming{}, false
		}
	}
	if in.text == "" {
		return incoming{}, false
	}
	in.privateAuthorized = value(msg.ChatType) == "p2p"
	return in, true
}
