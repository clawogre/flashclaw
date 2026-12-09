package telegram

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-telegram/bot"

	"flashclaw/internal/conversation"
)

type recoveryWorkKey struct{}

type recoveryWork struct {
	state      *conversation.Recovery
	ready      <-chan struct{}
	slots      chan struct{}
	authorized func(context.Context) bool
}

// The SDK starts its update worker alongside the poller. The first getUpdates
// request is a readiness signal even for topics that have no incoming updates.
type recoveryPollingClient struct {
	mediaAPIClient
	ready chan struct{}
	once  sync.Once
}

func (c *recoveryPollingClient) Do(request *http.Request) (*http.Response, error) {
	if request.Context().Err() == nil && strings.HasSuffix(request.URL.Path, "/getUpdates") {
		c.once.Do(func() { close(c.ready) })
	}
	return c.mediaAPIClient.Do(request)
}

const restartProgressLine = conversation.RestartProgressLine

func recoveryReceipt(progress acknowledgedProgress) conversation.RecoveryProgress {
	if progress.MessageID <= 0 {
		return conversation.RecoveryProgress{}
	}
	return conversation.RecoveryProgress{MessageID: strconv.Itoa(progress.MessageID), Text: progress.Text}
}

func announceRestart(ctx context.Context, b *bot.Bot, key conversation.Key, previous conversation.RecoveryProgress) (acknowledgedProgress, error) {
	var progress acknowledgedProgress
	_, err := conversation.PublishRecoveryProgress(ctx, previous, timestampProgressLine(restartProgressLine),
		func(ctx context.Context, messageID, text string) (conversation.RecoveryProgress, error) {
			id := 0
			if messageID != "" {
				var err error
				id, err = strconv.Atoi(messageID)
				if err != nil || id <= 0 || utf16Units(text) > turnProgressMaxUTF16 {
					return conversation.RecoveryProgress{}, conversation.ErrProgressUnavailable
				}
			}
			receipt, err := sendShutdownProgress(ctx, b, key, id, text)
			progress = receipt
			return recoveryReceipt(receipt), err
		}, func(err error) bool {
			return canFallbackProgressEdit(err) || err == errTelegramUnconfirmed
		})
	return progress, err
}
