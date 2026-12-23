package telegram

import (
	"encoding/json"
	"strconv"

	"github.com/go-telegram/bot/models"

	"flashclaw/internal/conversation"
	"flashclaw/internal/promptmenu"
	"flashclaw/internal/storage/sqlite"
)

// A replayed native input passes exactly the same sender, topic, entity and
// command classification as live ingress. Only an explicitly marked incognito
// reset can replay as a command; no background event can come from a journal body.
func journaledInput(in incoming) bool {
	return in.incognito || in.command == "" && !in.replyTo.marked && (in.text != "" || in.attachment != nil || in.albumGroup != "")
}

func restorePendingInput(row sqlite.PendingInput, key conversation.Key, userID, botID int64, me *models.BotFullInfo, issued *questionMessages) (incoming, bool) {
	var message models.Message
	if json.Unmarshal(row.Payload, &message) != nil || message.ID <= 0 || strconv.Itoa(message.ID) != row.NativeKey || messageKey(&message) != key {
		return incoming{}, false
	}
	command, args, ignored := telegramCommandArgs(&message, me)
	incognito := promptmenu.Requested(command, args)
	if ignored || (command != "" && !incognito) || incognito != row.IncognitoReset {
		return incoming{}, false
	}
	actual, in, ok := route(&message, key.ChatID, userID, botID, command, issued)
	in.incognito = incognito
	if !ok || actual != key || !journaledInput(in) {
		return incoming{}, false
	}
	in.pendingID = row.ID
	in.recovered = true
	return in, true
}
