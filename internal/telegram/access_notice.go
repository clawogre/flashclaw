package telegram

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const accessNoticeQueueSize = 8

type accessNotice struct {
	key       conversation.Key
	userID    int64
	messageID int
}

func humanSender(m *models.Message) bool {
	return m != nil && m.ID > 0 && m.From != nil && m.From.ID > 0 && !m.From.IsBot && m.SenderChat == nil
}

// Only actual user content warrants a reply, not service events or bot messages.
func newAccessNotice(m *models.Message) (accessNotice, bool) {
	if !humanSender(m) || m.Chat.ID == 0 || m.IsAutomaticForward {
		return accessNotice{}, false
	}
	switch m.Chat.Type {
	case models.ChatTypePrivate, models.ChatTypeGroup, models.ChatTypeSupergroup:
	default:
		return accessNotice{}, false
	}
	if strings.TrimSpace(m.Text) == "" && strings.TrimSpace(m.Caption) == "" && m.RichMessage == nil &&
		m.Document == nil && len(m.Photo) == 0 && m.Animation == nil && m.Audio == nil && m.Sticker == nil &&
		m.Video == nil && m.VideoNote == nil && m.Voice == nil && m.Contact == nil && m.Location == nil &&
		m.Venue == nil && m.Poll == nil && m.Dice == nil && m.Story == nil && m.Game == nil {
		return accessNotice{}, false
	}
	return accessNotice{key: messageKey(m), userID: m.From.ID, messageID: m.ID}, true
}

// One bounded, independently paced worker handles discovery without allocating
// a topic, downloading media, or running inference for untrusted senders.
func runAccessNotices(ctx context.Context, b *bot.Bot, notices <-chan accessNotice, pacers map[int64]*messagePacer, global *messagePacer) {
	globalCtx := context.WithValue(ctx, messagePacerKey{}, global)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case notice := <-notices:
			sendAccessNotice(globalCtx, b, notice, pacers[notice.key.ChatID])
		}
	}
}

func sendAccessNotice(globalCtx context.Context, b *bot.Bot, notice accessNotice, chatPacer *messagePacer) {
	ctx, cancel := context.WithTimeout(globalCtx, sendTimeout)
	defer cancel()
	if paceTelegramMessage(ctx, true) != nil {
		return
	}
	if chatPacer != nil {
		ctx = context.WithValue(ctx, messagePacerKey{}, chatPacer)
		if paceTelegramMessage(ctx, true) != nil {
			return
		}
	}
	chatLabel := "聊天 ID"
	if notice.key.ChatID < 0 {
		chatLabel = "群 ID"
	}
	_, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID: notice.key.ChatID, MessageThreadID: notice.key.ThreadID,
		Text:            fmt.Sprintf("未授权。你的用户 ID：%d；%s：%d。", notice.userID, chatLabel, notice.key.ChatID),
		ReplyParameters: &models.ReplyParameters{MessageID: notice.messageID},
	})
	noteTelegramThrottle(globalCtx, err)
	if chatPacer != nil {
		noteTelegramThrottle(ctx, err)
	}
}
