package telegram

import (
	"strings"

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
		if m.Quote.Text != "" {
			return &conversation.TelegramReplyReference{Text: &m.Quote.Text}
		}
		var excerpt strings.Builder
		for _, part := range m.Quote.RichTexts {
			appendQuoteText(&excerpt, part)
		}
		text := excerpt.String()
		if text == "" {
			return &conversation.TelegramReplyReference{}
		}
		return &conversation.TelegramReplyReference{Text: &text}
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

// appendQuoteText copies visible labels and literal text carried by the excerpt.
func appendQuoteText(excerpt *strings.Builder, part models.RichText) {
	var child *models.RichText
	switch part.Type {
	case "":
		if part.Array == nil {
			excerpt.WriteString(part.PlainText)
		}
		for _, entry := range part.Array {
			appendQuoteText(excerpt, entry)
		}
	case models.RichTextTypeBold:
		if part.RichTextBold != nil {
			child = &part.RichTextBold.Text
		}
	case models.RichTextTypeItalic:
		if part.RichTextItalic != nil {
			child = &part.RichTextItalic.Text
		}
	case models.RichTextTypeUnderline:
		if part.RichTextUnderline != nil {
			child = &part.RichTextUnderline.Text
		}
	case models.RichTextTypeStrikethrough:
		if part.RichTextStrikethrough != nil {
			child = &part.RichTextStrikethrough.Text
		}
	case models.RichTextTypeSpoiler:
		if part.RichTextSpoiler != nil {
			child = &part.RichTextSpoiler.Text
		}
	case models.RichTextTypeDateTime:
		if part.RichTextDateTime != nil {
			child = &part.RichTextDateTime.Text
		}
	case models.RichTextTypeTextMention:
		if part.RichTextTextMention != nil {
			child = &part.RichTextTextMention.Text
		}
	case models.RichTextTypeSubscript:
		if part.RichTextSubscript != nil {
			child = &part.RichTextSubscript.Text
		}
	case models.RichTextTypeSuperscript:
		if part.RichTextSuperscript != nil {
			child = &part.RichTextSuperscript.Text
		}
	case models.RichTextTypeMarked:
		if part.RichTextMarked != nil {
			child = &part.RichTextMarked.Text
		}
	case models.RichTextTypeCode:
		if part.RichTextCode != nil {
			child = &part.RichTextCode.Text
		}
	case models.RichTextTypeURL:
		if part.RichTextURL != nil {
			child = &part.RichTextURL.Text
		}
	case models.RichTextTypeEmailAddress:
		if part.RichTextEmailAddress != nil {
			child = &part.RichTextEmailAddress.Text
		}
	case models.RichTextTypePhoneNumber:
		if part.RichTextPhoneNumber != nil {
			child = &part.RichTextPhoneNumber.Text
		}
	case models.RichTextTypeBankCardNumber:
		if part.RichTextBankCardNumber != nil {
			child = &part.RichTextBankCardNumber.Text
		}
	case models.RichTextTypeTonAddress:
		if part.RichTextTonAddress != nil {
			child = &part.RichTextTonAddress.Text
		}
	case models.RichTextTypeMention:
		if part.RichTextMention != nil {
			child = &part.RichTextMention.Text
		}
	case models.RichTextTypeHashtag:
		if part.RichTextHashtag != nil {
			child = &part.RichTextHashtag.Text
		}
	case models.RichTextTypeCashtag:
		if part.RichTextCashtag != nil {
			child = &part.RichTextCashtag.Text
		}
	case models.RichTextTypeBotCommand:
		if part.RichTextBotCommand != nil {
			child = &part.RichTextBotCommand.Text
		}
	case models.RichTextTypeButton:
		if part.RichTextButton != nil {
			child = &part.RichTextButton.Button.Text
		}
	case models.RichTextTypeAnchorLink:
		if part.RichTextAnchorLink != nil {
			child = &part.RichTextAnchorLink.Text
		}
	case models.RichTextTypeReference:
		if part.RichTextReference != nil {
			child = &part.RichTextReference.Text
		}
	case models.RichTextTypeReferenceLink:
		if part.RichTextReferenceLink != nil {
			child = &part.RichTextReferenceLink.Text
		}
	case models.RichTextTypeCustomEmoji:
		if part.RichTextCustomEmoji != nil {
			excerpt.WriteString(part.RichTextCustomEmoji.AlternativeText)
		}
	}
	if child != nil {
		appendQuoteText(excerpt, *child)
	}
}
