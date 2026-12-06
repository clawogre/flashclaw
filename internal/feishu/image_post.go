package feishu

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/config"
)

type imagePostNode struct {
	Tag    string `json:"tag"`
	Text   string `json:"text"`
	UserID string `json:"user_id"`
	// Keep malformed keys distinguishable from a malformed post body.
	ImageKey jsontext.Value `json:"image_key"`
}

func classifyGroupImagePost(cfg config.Feishu, msg *larkim.EventMessage, in incoming) incoming {
	if value(msg.ChatType) != "group" || !slices.Contains(cfg.GroupChatIDs, in.chat) || cfg.Validate() != nil {
		return incoming{}
	}
	raw := value(msg.Content)
	var body struct {
		Title   string            `json:"title"`
		Content [][]imagePostNode `json:"content"`
	}
	// Ignore display metadata while decoding only the typed post fields.
	// The decoder still rejects duplicate object keys.
	if len(raw) > maxMessageBody || json.Unmarshal([]byte(raw), &body) != nil {
		return incoming{}
	}
	mentions, ok := messageMentions(msg.Mentions)
	if !ok {
		return incoming{}
	}
	mentioned := false
	lines := []string{body.Title}
	for _, paragraph := range body.Content {
		var line strings.Builder
		for _, node := range paragraph {
			switch node.Tag {
			case "at":
				key := node.UserID
				if key != "" && mentionToken.FindString(key) == key && mentions[key].isBot(cfg.BotOpenID) {
					mentioned = true
				}
			case "img":
				if in.image {
					return incoming{}
				}
				in.image = true
				var key string
				if json.Unmarshal(node.ImageKey, &key) == nil && imageKeyPattern.MatchString(key) {
					in.imageKey = key
				}
			case "text", "a":
				line.WriteString(node.Text)
			}
		}
		lines = append(lines, line.String())
	}
	if !in.image || (!mentioned && !slices.Contains(cfg.GroupNoMentionChatIDs, in.chat)) {
		return incoming{}
	}
	in.group = true
	in.text = strings.TrimSpace(strings.Join(lines, "\n"))
	in.quoteText()
	if !withinTextLimit(in.text) {
		return incoming{}
	}
	return in
}
