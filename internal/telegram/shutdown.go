package telegram

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const shutdownTimeout = time.Minute

const shutdownProgressLine = "🔴 服务正在退出…"

// The service owns one grace period for every topic. Ordinary startup cleanup
// cancels both lifetimes immediately.
func serviceShutdown(parent context.Context) (work, output context.Context, observeStop, closeService func()) {
	base := context.WithoutCancel(parent)
	endDeadline := func() {}
	if deadline, ok := parent.Deadline(); ok {
		base, endDeadline = context.WithDeadline(base, deadline)
	}
	immediate, cancelWork := context.WithCancelCause(base)
	grace, cancelGrace := context.WithCancelCause(base)
	var mu sync.Mutex
	var timer *time.Timer
	closed := false
	begin := func() {
		mu.Lock()
		defer mu.Unlock()
		if closed || timer != nil {
			return
		}
		timer = time.AfterFunc(shutdownTimeout, func() { cancelGrace(context.DeadlineExceeded) })
		cancelWork(conversation.ErrShutdown)
	}
	unwatch := context.AfterFunc(parent, begin)
	observeStop = func() {
		if parent.Err() != nil {
			begin()
		}
	}
	observeStop()
	return conversation.WithShutdownGrace(immediate, grace), grace, observeStop, func() {
		unwatch()
		mu.Lock()
		defer mu.Unlock()
		closed = true
		if timer != nil {
			timer.Stop()
		}
		cancelWork(context.Canceled)
		cancelGrace(context.Canceled)
		endDeadline()
	}
}

type topicShutdownKey struct{}

type topicShutdown struct {
	interrupted bool // owned by the topic worker
	mu          sync.Mutex
	progress    acknowledgedProgress
}

// This snapshot contains only the acknowledged, Telegram-limited edit payload.
type acknowledgedProgress struct {
	MessageID int
	Text      string
	version   uint64
}

func markTopicInterrupted(ctx context.Context) {
	if state, _ := ctx.Value(topicShutdownKey{}).(*topicShutdown); state != nil {
		state.interrupted = true
	}
}

func noteShutdownProgress(ctx context.Context, id int, text string, version uint64) {
	if state, _ := ctx.Value(topicShutdownKey{}).(*topicShutdown); state != nil {
		state.mu.Lock()
		defer state.mu.Unlock()
		if id > state.progress.MessageID || (id == state.progress.MessageID && version >= state.progress.version) {
			state.progress = acknowledgedProgress{MessageID: id, Text: text, version: version}
		}
	}
}

func (s *topicShutdown) acknowledged() acknowledgedProgress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress
}

func (s *topicShutdown) publish(ctx context.Context, b *bot.Bot, k conversation.Key, lines []string, logger *zap.Logger) acknowledgedProgress {
	ctx = conversation.ShutdownGrace(ctx)
	version, release := reserveProgressVersion(ctx, k.ChatID)
	defer release()
	previous := s.acknowledged()
	var last acknowledgedProgress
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
		progress, err := sendProgressSnapshot(ctx, b, k, previous.MessageID, text, version)
		if err != nil {
			if previous.MessageID != 0 && canFallbackProgressEdit(err) {
				previous = acknowledgedProgress{}
				continue
			}
			if ctx.Err() == nil {
				logger.Warn("Telegram shutdown progress was not acknowledged")
			}
			return last
		}
		last = progress
		lines = lines[count:]
		previous = acknowledgedProgress{}
	}
	return last
}

func canFallbackProgressEdit(err error) bool {
	return errors.Is(err, bot.ErrorBadRequest) || errors.Is(err, bot.ErrorNotFound)
}

func sendShutdownProgress(ctx context.Context, b *bot.Bot, k conversation.Key, id int, text string) (acknowledgedProgress, error) {
	version, release := reserveProgressVersion(ctx, k.ChatID)
	version.messageID = id
	defer release()
	return sendProgressSnapshot(ctx, b, k, id, text, version)
}

func sendProgressSnapshot(ctx context.Context, b *bot.Bot, k conversation.Key, id int, text string, version progressVersion) (acknowledgedProgress, error) {
	entities := []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote, Length: utf16Units(text)}}
	preview := &models.LinkPreviewOptions{IsDisabled: bot.True()}
	if id != 0 {
		message, err := queueTelegramMessage(ctx, k.ChatID, outboxEditProgress, reasoningSummaryRequestTimeout, version, func(request context.Context) (*models.Message, error) {
			return b.EditMessageText(request, &bot.EditMessageTextParams{
				ChatID: k.ChatID, MessageID: id, Text: text, Entities: entities, LinkPreviewOptions: preview,
			})
		})
		if err != nil {
			return acknowledgedProgress{}, err
		}
		if !acknowledgesTopic(message, k) || message.ID != id {
			return acknowledgedProgress{}, errTelegramUnconfirmed
		}
		return acknowledgedProgress{MessageID: id, Text: text, version: version.number}, nil
	}
	message, err := sendTelegram(ctx, k.ChatID, outboxSendProgress, reasoningSummaryRequestTimeout, b.SendMessage, &bot.SendMessageParams{
		ChatID: k.ChatID, MessageThreadID: k.ThreadID, Text: text, Entities: entities, LinkPreviewOptions: preview,
	})
	if err != nil {
		return acknowledgedProgress{}, err
	}
	if !acknowledgesTopic(message, k) {
		return acknowledgedProgress{}, errTelegramUnconfirmed
	}
	return acknowledgedProgress{MessageID: message.ID, Text: text, version: version.number}, nil
}

func (item incoming) isUserInput() bool {
	return item != (incoming{}) && item.ticker == nil && item.completion == nil && !item.restart
}

func previewInput(text, caption string, item incoming) string {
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
	}
	if item.callback != nil {
		return "按钮"
	}
	return "消息"
}
