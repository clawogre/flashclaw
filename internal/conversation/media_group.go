package conversation

import (
	"fmt"
	"slices"
	"strings"
)

// MediaGroup records an admitted Telegram group in message-ID order.
type MediaGroup struct {
	ID      string
	UserID  int64
	Kind    string
	Members []MediaGroupMember
}

type MediaGroupMember struct {
	MessageID int
	Reference string
	Kind      string
	Caption   string
}

// ImageGroupInPrefix reports whether an earlier typed user message represents
// the same ordered group. Literal image references never establish identity.
func ImageGroupInPrefix(prefix []Message, message Message) bool {
	if message.ImageGroupID == "" || len(message.ImageIDs) == 0 {
		return false
	}
	for _, prior := range prefix {
		if prior.Role == "user" && prior.ImageGroupID == message.ImageGroupID && slices.Equal(prior.ImageIDs, message.ImageIDs) {
			return true
		}
	}
	return false
}

// ImageReferenceLabel pairs each native part with its runtime image ID.
func ImageReferenceLabel(message Message) string {
	if !message.LabelImageIDs || len(message.ImageIDs) == 0 {
		return ""
	}
	var label strings.Builder
	heading := "Telegram photo image references (in image part order):"
	if message.ScopedImageIDs {
		heading = "Image references scoped to this chat (in image part order):"
	}
	label.WriteString(heading)
	for i, id := range message.ImageIDs {
		fmt.Fprintf(&label, "\n%d. image://%s", i+1, id)
	}
	return label.String()
}

func TelegramImageGroupReference(message Message) string {
	const prefix = "Telegram reply references the complete media group shown in an earlier user message. Native-image positions refer to the earlier message’s photo payloads."
	message.LabelImageIDs = true
	return prefix + "\n" + ImageReferenceLabel(message) + "\n\n" + message.Content
}
