package telegram

import (
	"encoding/json"
	"strconv"

	"github.com/go-telegram/bot/models"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
)

// A replayed native text passes exactly the same sender, topic, entity and
// command classification as live ingress. Never reconstruct control commands
// or synthetic background events from a journal body.
func journaledInput(in incoming) bool {
	return in.command == "" && (in.text != "" && in.attachment == nil || in.asyncFile()) && in.albumGroup == "" && in.photoReply == nil && in.groupReply == nil && !in.replyTo.marked
}

func restorePendingInput(row sqlite.PendingInput, key conversation.Key, userID, botID int64, me *models.BotFullInfo, issued *questionMessages) (incoming, bool) {
	var message models.Message
	if json.Unmarshal(row.Payload, &message) != nil || message.ID <= 0 || strconv.Itoa(message.ID) != row.NativeKey || messageKey(&message) != key {
		return incoming{}, false
	}
	if command, ignored := telegramCommand(&message, me); command != "" || ignored {
		return incoming{}, false
	}
	actual, in, ok := route(&message, key.ChatID, userID, botID, "", issued)
	if !ok || actual != key || !journaledInput(in) {
		return incoming{}, false
	}
	in.pendingID = row.ID
	return in, true
}
