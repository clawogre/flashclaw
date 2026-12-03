package telegram

import (
	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func textReplyReference(m *models.Message, key conversation.Key) *conversation.TelegramReplyReference {
	target := m.ReplyToMessage
	sameScope := m.ExternalReply == nil && target != nil && messageKey(target) == key
	if sameScope && target.Text == "" && (target.Caption != "" || target.MediaGroupID != "" || messageAttachment(target) != nil) {
		return nil
	}
	if m.Quote != nil {
		if m.Quote.Text == "" {
			return &conversation.TelegramReplyReference{}
		}
		return &conversation.TelegramReplyReference{Text: &m.Quote.Text}
	}
	if m.ExternalReply != nil || target != nil && !sameScope {
		return &conversation.TelegramReplyReference{}
	}
	if sameScope {
		if target.Text != "" {
			return &conversation.TelegramReplyReference{Text: &target.Text}
		}
		if text := closedQuestionRichText(target.RichMessage); text != "" {
			return &conversation.TelegramReplyReference{Text: &text}
		}
	}
	return nil
}
