package telegram

import (
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func directVisualText(m *models.Message, entities []models.MessageEntity) bool {
	return visualMessageSender(m) && m.Quote == nil && m.ForwardOrigin == nil && m.ExternalReply == nil &&
		!slices.ContainsFunc(entities, func(entity models.MessageEntity) bool {
			switch entity.Type {
			case models.MessageEntityTypeBlockquote, models.MessageEntityTypeExpandableBlockquote, models.MessageEntityTypePre:
				return true
			}
			return false
		})
}

func visualCommand(text, command string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), command)
	if !ok {
		return "", false
	}
	if rest == "" {
		return "", true
	}
	question := strings.TrimLeftFunc(rest, unicode.IsSpace)
	return strings.TrimSpace(question), len(question) < len(rest)
}

func documentVisualQuestion(text string) (string, bool) {
	if question, ok := visualCommand(text, "看看这张图"); ok {
		return question, true
	}
	return visualCommand(text, "看图")
}

func localVisualCommand(text string) (path, question string, ok bool) {
	for _, command := range []string{"看图", "看看"} {
		rest, matched := visualCommand(text, command)
		if !matched {
			continue
		}
		if quoted, ok := strings.CutPrefix(rest, "`"); ok {
			path, trailing, closed := strings.Cut(quoted, "`")
			question := strings.TrimLeftFunc(trailing, unicode.IsSpace)
			if closed && path != "" && (trailing == "" || len(question) < len(trailing)) {
				return path, strings.TrimSpace(question), true
			}
		} else if !strings.ContainsAny(rest, "`:\\") && !strings.ContainsFunc(rest, unicode.IsSpace) {
			switch strings.ToLower(filepath.Ext(rest)) {
			case ".jpeg", ".jpg", ".png", ".webp", ".gif":
				return rest, "", true
			}
		}
	}
	return "", "", false
}

func replyDocument(m *models.Message, key conversation.Key, userID int64) *attachment {
	target := m.ReplyToMessage
	if !visualMessageSender(target) || target.ForwardOrigin != nil || target.ID >= m.ID ||
		target.From.ID != userID || messageKey(target) != key {
		return nil
	}
	if document := messageAttachment(target); document != nil && document.kind == "document" {
		return document
	}
	return nil
}

// Only route assigns a visual file request, after checking the Telegram sender.
func (item *incoming) routeVisualFile(m *models.Message, key conversation.Key, userID int64) {
	if item.command != "" || item.replyTo.marked {
		return
	}
	if item.attachment != nil {
		if item.attachment.kind == "document" && directVisualText(m, m.CaptionEntities) {
			if question, ok := documentVisualQuestion(m.Caption); ok {
				item.visualDocument, item.text = item.attachment, question
			}
		}
		return
	}
	if !directVisualText(m, m.Entities) {
		return
	}
	if m.ReplyToMessage != nil && m.ReplyToMessage.Document != nil {
		if question, ok := documentVisualQuestion(item.text); ok {
			if document := replyDocument(m, key, userID); document != nil {
				item.visualDocument, item.text = document, question
			}
		}
		return
	}
	if path, question, ok := localVisualCommand(item.text); ok {
		item.localVisualPath, item.text = path, question
	}
}
