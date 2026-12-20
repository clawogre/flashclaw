package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

const shutdownProgressLine = conversation.ShutdownProgressLine

type topicShutdownKey struct{}

type topicShutdown struct {
	interrupted bool // owned by the topic worker
	turnID      string
	turnRowID   int64
	mu          sync.Mutex
	progress    acknowledgedProgress
}

// Keep the acknowledged raw text and its zero-based rendering metadata.
type acknowledgedProgress struct {
	MessageID  int
	Text       string
	formatting progressFormatting
	version    uint64
}

func markTopicInterrupted(ctx context.Context, turnID string, rowID int64) {
	if state, _ := ctx.Value(topicShutdownKey{}).(*topicShutdown); state != nil {
		state.interrupted, state.turnID, state.turnRowID = true, turnID, rowID
	}
}

func noteShutdownProgress(ctx context.Context, progress acknowledgedProgress) {
	if state, _ := ctx.Value(topicShutdownKey{}).(*topicShutdown); state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		if progress.MessageID > state.progress.MessageID || (progress.MessageID == state.progress.MessageID && progress.version >= state.progress.version) {
			state.progress = progress
		}
	}
}

func (s *topicShutdown) acknowledged() acknowledgedProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress
}

func (s *topicShutdown) publish(ctx context.Context, b *bot.Bot, k conversation.Key, lines []string, logger *zap.Logger) conversation.ShutdownNoticeResult {
	ctx = conversation.ShutdownGrace(ctx)
	version, release := reserveProgressVersion(ctx, k.ChatID)
	defer release()
	previous := s.acknowledged()
	at := time.Now()
	lines = slices.Clone(lines)
	for i, line := range lines {
		lines[i] = turnprogress.Timestamp(at, turnprogress.SingleLine(line))
	}
	var last acknowledgedProgress
	total := len(lines)
	for len(lines) != 0 && ctx.Err() == nil {
		version.messageID = previous.MessageID
		count := 0
		base := previous.Text
		var text string
		for _, line := range lines {
			next := line
			if base != "" {
				next = base + "\n" + line
			}
			if utf16Units(next) > turnProgressMaxUTF16 {
				break
			}
			count++
			base, text = next, next
		}
		if count == 0 {
			previous = acknowledgedProgress{}
			continue
		}
		progress, err := sendProgressSnapshot(ctx, b, k, previous.MessageID, text, version, previous.formatting)
		if err != nil {
			if previous.MessageID != 0 && canFallbackProgressEdit(err) {
				previous = acknowledgedProgress{}
				continue
			}
			if ctx.Err() == nil {
				logger.Warn("Telegram shutdown progress was not acknowledged")
			}
			break
		}
		last = progress
		lines = lines[count:]
		previous = acknowledgedProgress{}
	}
	return conversation.ShutdownNoticeResult{Receipt: recoveryReceipt(last), ConfirmedLines: total - len(lines)}
}

func canFallbackProgressEdit(err error) bool {
	return errors.Is(err, bot.ErrorBadRequest) || errors.Is(err, bot.ErrorNotFound)
}

func sendShutdownProgress(ctx context.Context, b *bot.Bot, k conversation.Key, id int, text string, formatting progressFormatting) (acknowledgedProgress, error) {
	version, release := reserveProgressVersion(ctx, k.ChatID)
	version.messageID = id
	defer release()
	return sendProgressSnapshot(ctx, b, k, id, text, version, formatting)
}

func sendProgressSnapshot(ctx context.Context, b *bot.Bot, k conversation.Key, id int, text string, version progressVersion, formatting progressFormatting) (acknowledgedProgress, error) {
	rich := richProgress(text, formatting)
	kind := outboxSendProgress
	if id != 0 {
		kind = outboxEditProgress
	}
	message, err := queueTelegramMessage(ctx, k.ChatID, kind, reasoningSummaryRequestTimeout, version, func(request context.Context) (*models.Message, error) {
		if id != 0 {
			return editRichProgress(request, b, k, id, rich)
		}
		return sendRichProgress(request, b, k, rich)
	})
	if err != nil {
		return acknowledgedProgress{}, err
	}
	if !acknowledgesTopic(message, k) || (id != 0 && message.ID != id) {
		return acknowledgedProgress{}, errTelegramUnconfirmed
	}
	return acknowledgedProgress{MessageID: message.ID, Text: text, formatting: formatting, version: version.number}, nil
}

func (item incoming) isUserInput() bool {
	return item != (incoming{}) && item.ticker == nil && item.completion == nil && !item.restart
}

func previewInput(text, caption string, item incoming) string {
	if item.command != "" {
		return "/" + string(item.command)
	}
	if text == "" {
		text = caption
	}
	kind := item.albumKind
	if item.attachment != nil {
		kind = item.attachment.kind
		if text == "" {
			text = item.attachment.caption
		}
	}
	if text != "" {
		count := 0
		for index := range text {
			if count == 8 {
				return text[:index] + "…"
			}
			count++
		}
		return strings.Clone(text)
	}
	switch kind {
	case "photo":
		return "图片"
	case "document":
		return "文件"
	case "video", "video_note":
		return "视频"
	case "voice":
		return "语音"
	case "audio":
		return "音频"
	}
	if item.callback != nil {
		return "按钮"
	}
	return "消息"
}
