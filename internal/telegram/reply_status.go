package telegram

import (
	"context"
	"errors"
	"time"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	replyStatusTimeout = time.Second
	typingRefresh      = 4 * time.Second // Telegram expires chat actions after at most five seconds.
)

// markReceived attempts a single reaction and reports whether typing should be attempted.
func markReceived(ctx context.Context, b *bot.Bot, k conversation.Key, messageID int) bool {
	if !telegramStatusAllowed(ctx, k.ChatID) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, replyStatusTimeout)
	defer cancel()
	// A chat may disallow this reaction. Status feedback is best effort.
	_, err := b.SetMessageReaction(ctx, &bot.SetMessageReactionParams{
		ChatID:    k.ChatID,
		MessageID: messageID,
		Reaction: []models.ReactionType{{
			Type:              models.ReactionTypeTypeEmoji,
			ReactionTypeEmoji: &models.ReactionTypeEmoji{Emoji: "⚡"},
		}},
	})
	// Avoid sending optional chat actions after Telegram rate-limits this turn.
	var limited *bot.TooManyRequestsError
	return !errors.As(err, &limited)
}

func keepTyping(ctx context.Context, b *bot.Bot, k conversation.Key, refresh time.Duration) {
	ticker := time.NewTicker(refresh)
	defer ticker.Stop()
	for ctx.Err() == nil && telegramStatusAllowed(ctx, k.ChatID) {
		requestCtx, cancel := context.WithTimeout(ctx, replyStatusTimeout)
		ok, err := b.SendChatAction(requestCtx, &bot.SendChatActionParams{
			ChatID:          k.ChatID,
			MessageThreadID: k.ThreadID,
			Action:          models.ChatActionTyping,
		})
		cancel()
		if err != nil || !ok {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
