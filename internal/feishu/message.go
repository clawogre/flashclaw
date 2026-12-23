// Package feishu handles conversations over the Feishu CN bot connection.
package feishu

import (
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/artifact"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/promptmenu"
)

type incoming struct {
	download            *downloadBatch
	fileNote            string
	pendingID           int64
	pendingNative       string
	extended            *extendedInbound
	sticker             bool
	command             chatcommands.Name
	incognito           bool
	menu                *menuClick
	chat                string
	id                  string
	text                string
	image               bool
	imageKey            string
	postMedia           *postMediaBatch
	postNotice          string
	fileBody            *string
	fileParent          string
	fileErr             error
	receiptChecked      bool
	replyUUIDSuffix     string
	artifactTimerTurnID int64
	group               bool
	privateAuthorized   bool
	artifactText        bool
	artifactPostBody    *string
	quotedTimer         bool
	questionClick       *questionClick
	questionContext     string
	nativeReplyID       string
}

func (in incoming) authoredInput() *conversation.AuthoredInput {
	if !in.artifactText || !messageID.MatchString(in.id) || in.command != "" || in.menu != nil || in.questionClick != nil || in.postNotice != "" {
		return nil
	}
	body := ""
	if in.artifactPostBody == nil {
		body = artifact.AuthoredText(in.text)
	} else {
		body = *in.artifactPostBody
	}
	return (&conversation.AuthoredInput{MessageID: in.id, Text: body}).Provenance()
}

const maxMessageBody = 32 << 10

var (
	chatID             = regexp.MustCompile(`^oc_[A-Za-z0-9]{1,64}$`)
	messageID          = regexp.MustCompile(`^om_[A-Za-z0-9]{1,128}$`)
	mentionToken       = regexp.MustCompile(`@_user_[1-9][0-9]*`)
	noticeMentionToken = regexp.MustCompile(`@_user_[1-9][0-9]*|@_all\b`)
)

func value(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func classifyMessage(cfg config.Feishu, evt *larkim.P2MessageReceiveV1) (incoming, messageKey) {
	if evt == nil || evt.EventV2Base == nil || evt.Schema != "2.0" || evt.EventV2Base.Header == nil ||
		evt.EventV2Base.Header.AppID != cfg.AppID || evt.EventV2Base.Header.EventType != "im.message.receive_v1" ||
		strings.TrimSpace(evt.EventV2Base.Header.EventID) == "" || evt.Event == nil {
		return incoming{}, messageKey{}
	}
	sender, msg := evt.Event.Sender, evt.Event.Message
	if sender == nil || sender.SenderId == nil || value(sender.SenderType) != "user" ||
		value(sender.SenderId.OpenId) != cfg.UserOpenID || msg == nil ||
		value(msg.ThreadId) != "" {
		return incoming{}, messageKey{}
	}
	in := incoming{chat: value(msg.ChatId), id: value(msg.MessageId)}
	if !chatID.MatchString(in.chat) || !messageID.MatchString(in.id) {
		return incoming{}, messageKey{}
	}
	in.privateAuthorized = value(msg.ChatType) == "p2p"
	if in.privateAuthorized && slices.Contains(cfg.GroupChatIDs, in.chat) {
		return incoming{}, messageKey{}
	}
	if kind := value(msg.MessageType); isExtendedInbound(kind) || kind == "sticker" {
		if kind == "sticker" {
			if in.privateAuthorized {
				in.sticker = true
				return in, messageKey{}
			}
			return incoming{}, messageKey{}
		}
		in.group = value(msg.ChatType) == "group" && slices.Contains(cfg.GroupChatIDs, in.chat) && slices.Contains(cfg.GroupNoMentionChatIDs, in.chat)
		if !in.privateAuthorized && !in.group {
			return incoming{}, messageKey{}
		}
		in.extended = &extendedInbound{kind: kind, source: in.id, content: value(msg.Content)}
		return in, messageKey{}
	}
	switch value(msg.MessageType) {
	case "file":
		in.group = value(msg.ChatType) == "group" && slices.Contains(cfg.GroupChatIDs, in.chat)
		if !in.privateAuthorized && !in.group {
			return incoming{}, messageKey{}
		}
		body := value(msg.Content)
		if len(body) > maxMessageBody {
			body = ""
		}
		in.fileBody = &body
		return in, messageKey{}
	case "image":
		if !in.privateAuthorized {
			if value(msg.ChatType) != "group" || !slices.Contains(cfg.GroupChatIDs, in.chat) ||
				!slices.Contains(cfg.GroupNoMentionChatIDs, in.chat) {
				return incoming{}, messageKey{}
			}
			in.group = true
		}
		in.image = true
		in.imageKey = parseImageKey(value(msg.Content))
		return in, messageKey{}
	case "post":
		return classifyRichPost(cfg, msg, in), messageKey{}
	case "text":
	default:
		return incoming{}, messageKey{}
	}
	raw := value(msg.Content)
	var body struct {
		Text string `json:"text"`
	}
	// The SDK has already delivered the callback. Do not reject valid text
	// based on the size of its JSON encoding.
	if json.Unmarshal([]byte(raw), &body) != nil {
		return incoming{}, messageKey{}
	}
	commandText := body.Text
	unlisted := false
	switch value(msg.ChatType) {
	case "p2p":
		if mentions, ok := messageMentions(msg.Mentions); ok {
			commandText = stripCommandMentions(commandText, mentions, cfg.BotOpenID)
		}
	case "group":
		in.group = true
		mentions, ok := messageMentions(msg.Mentions)
		if !ok {
			return incoming{}, messageKey{}
		}
		originalText := body.Text
		mentioned := false
		body.Text = mentionToken.ReplaceAllStringFunc(body.Text, func(key string) string {
			who := mentions[key]
			if who.isBot(cfg.BotOpenID) {
				mentioned = true
				return ""
			}
			return key
		})
		commandText = stripCommandMentions(originalText, mentions, cfg.BotOpenID)
		unlisted = !slices.Contains(cfg.GroupChatIDs, in.chat)
		if !mentioned && (unlisted || !slices.Contains(cfg.GroupNoMentionChatIDs, in.chat)) {
			return incoming{}, messageKey{}
		}
		if !unlisted && mentioned {
			in.fileParent = value(msg.ParentId)
		}
		if unlisted {
			// Match against the original body so removing one mention cannot
			// create another placeholder. Raw spellings count as text here.
			text := noticeMentionToken.ReplaceAllStringFunc(originalText, func(key string) string {
				who := mentions[key]
				if who.openID == "all" ||
					(key != "@_all" && who.openID != "" && (who.kind == "" || who.kind == "user" || who.kind == "bot")) {
					return ""
				}
				return key
			})
			if strings.TrimSpace(text) == "" {
				return incoming{}, messageKey{}
			}
		}
	default:
		return incoming{}, messageKey{}
	}
	in.text = strings.TrimSpace(body.Text)
	if !unlisted {
		original := in.text
		in.quoteText()
		in.artifactText = original != "" && in.text == original
	}
	if in.text == "" && in.fileParent == "" {
		return incoming{}, messageKey{}
	}
	if unlisted {
		return incoming{}, messageKey{chat: in.chat, id: in.id}
	}
	command, args := chatcommands.Parse(commandText)
	in.command, in.incognito = command, promptmenu.Requested(command, args)
	if in.command == "" {
		// Feishu bot mentions are structured. Do not expose diagnostic text from
		// a handwritten /debug@... invocation to the model or a pending question.
		token, _ := chatcommands.SplitToken(commandText)
		if strings.HasPrefix(token, "/"+chatcommands.Debug+"@") {
			return incoming{}, messageKey{}
		}
	} else {
		in.fileParent, in.text = "", ""
		in.artifactText = false
	}
	if parent := value(msg.ParentId); messageID.MatchString(parent) {
		in.nativeReplyID = parent
	}
	return in, messageKey{}
}

// Use a separator rather than joining text on either side of a mention.
func stripCommandMentions(text string, mentions map[string]mentionIdentity, botID string) string {
	return mentionToken.ReplaceAllStringFunc(text, func(key string) string {
		if botID != "" && mentions[key].isBot(botID) {
			return " "
		}
		return key
	})
}

type mentionIdentity struct{ openID, kind string }

func (who mentionIdentity) isBot(openID string) bool {
	return who.openID == openID && (who.kind == "" || who.kind == "bot")
}

func messageMentions(entries []*larkim.MentionEvent) (map[string]mentionIdentity, bool) {
	mentions := make(map[string]mentionIdentity, len(entries))
	for _, m := range entries {
		if m == nil || value(m.Key) == "" {
			continue
		}
		key := value(m.Key)
		who := mentionIdentity{kind: value(m.MentionedType)}
		if m.Id != nil {
			who.openID = value(m.Id.OpenId)
		}
		if previous, exists := mentions[key]; exists && previous != who {
			return nil, false
		}
		mentions[key] = who
	}
	return mentions, true
}

func (in *incoming) quoteText() {
	quoted := conversation.QuoteFeishuTickerInput(in.text)
	in.quotedTimer = quoted != in.text
	in.text = conversation.QuoteFeishuShellCompletionInput(quoted)
}

// withinTextLimit bounds diagnostic output, not inbound messages.
func withinTextLimit(text string) bool {
	units := 0
	for _, r := range text {
		units += utf16.RuneLen(r)
		if units > conversation.MaxTextUnits {
			return false
		}
	}
	return true
}
