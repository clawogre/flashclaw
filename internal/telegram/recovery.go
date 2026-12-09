package telegram

import (
	"context"
	"encoding/json"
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

// Version the optional line metadata within the Telegram recovery receipt.
const progressReceiptPrefix = "\x1eTelegramProgress/"
const progressReceiptV1 = progressReceiptPrefix + "1 "

func recoveryReceipt(progress acknowledgedProgress) conversation.RecoveryProgress {
	if progress.MessageID <= 0 {
		return conversation.RecoveryProgress{}
	}
	text := progress.Text
	if len(progress.literalLines) != 0 {
		lines, _ := json.Marshal(progress.literalLines)
		text = progressReceiptV1 + string(lines) + "\n" + text
	}
	return conversation.RecoveryProgress{MessageID: strconv.Itoa(progress.MessageID), Text: text}
}

// Older receipts contain only raw display text.
func decodeProgressReceipt(previous conversation.RecoveryProgress) (conversation.RecoveryProgress, []int) {
	if !strings.HasPrefix(previous.Text, progressReceiptPrefix) {
		return previous, nil
	}
	header, text, ok := strings.Cut(previous.Text, "\n")
	data, versionOK := strings.CutPrefix(header, progressReceiptV1)
	var literalLines []int
	if !ok || !versionOK || json.Unmarshal([]byte(data), &literalLines) != nil {
		return conversation.RecoveryProgress{}, nil
	}
	last, maxLine := -1, strings.Count(text, "\n")
	for _, line := range literalLines {
		if line <= last || line > maxLine {
			return conversation.RecoveryProgress{}, nil
		}
		last = line
	}
	previous.Text = text
	return previous, literalLines
}

func announceRestart(ctx context.Context, b *bot.Bot, key conversation.Key, previous conversation.RecoveryProgress) (acknowledgedProgress, error) {
	var progress acknowledgedProgress
	previous, literalLines := decodeProgressReceipt(previous)
	_, err := conversation.PublishRecoveryProgress(ctx, previous, timestampProgressLine(restartProgressLine),
		func(ctx context.Context, messageID, text string) (conversation.RecoveryProgress, error) {
			id := 0
			var lines []int
			if messageID != "" {
				var err error
				id, err = strconv.Atoi(messageID)
				if err != nil || id <= 0 || utf16Units(text) > turnProgressMaxUTF16 {
					return conversation.RecoveryProgress{}, conversation.ErrProgressUnavailable
				}
				lines = literalLines
			}
			receipt, err := sendShutdownProgress(ctx, b, key, id, text, lines...)
			progress = receipt
			return recoveryReceipt(receipt), err
		}, func(err error) bool {
			return canFallbackProgressEdit(err) || err == errTelegramUnconfirmed
		})
	return progress, err
}
