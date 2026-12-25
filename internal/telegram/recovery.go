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
	"flashclaw/internal/turnprogress"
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
const progressReceiptV2 = progressReceiptPrefix + "2 "

func recoveryReceipt(progress acknowledgedProgress) conversation.RecoveryProgress {
	if progress.MessageID <= 0 {
		return conversation.RecoveryProgress{}
	}
	text := progress.Text
	if len(progress.formatting.Summary) > 0 || len(progress.formatting.InvalidTool) > 0 {
		data, _ := json.Marshal(progress.formatting)
		text = progressReceiptV2 + string(data) + "\n" + text
	} else if len(progress.formatting.Literal) > 0 {
		lines, _ := json.Marshal(progress.formatting.Literal)
		text = progressReceiptV1 + string(lines) + "\n" + text
	}
	return conversation.RecoveryProgress{MessageID: strconv.Itoa(progress.MessageID), Text: text}
}

// Older receipts contain only raw display text.
func decodeProgressReceipt(previous conversation.RecoveryProgress) (conversation.RecoveryProgress, progressFormatting) {
	if !strings.HasPrefix(previous.Text, progressReceiptPrefix) {
		return previous, progressFormatting{}
	}
	header, text, ok := strings.Cut(previous.Text, "\n")
	if !ok {
		return conversation.RecoveryProgress{}, progressFormatting{}
	}
	var formatting progressFormatting
	dataV1, v1 := strings.CutPrefix(header, progressReceiptV1)
	dataV2, v2 := strings.CutPrefix(header, progressReceiptV2)
	if v1 && json.Unmarshal([]byte(dataV1), &formatting.Literal) != nil ||
		v2 && json.Unmarshal([]byte(dataV2), &formatting) != nil || !v1 && !v2 {
		return conversation.RecoveryProgress{}, progressFormatting{}
	}
	maxLine := strings.Count(text, "\n")
	for _, lines := range [][]int{formatting.Literal, formatting.Summary, formatting.InvalidTool} {
		last := -1
		for _, line := range lines {
			if line <= last || line > maxLine {
				return conversation.RecoveryProgress{}, progressFormatting{}
			}
			last = line
		}
	}
	previous.Text = text
	return previous, formatting
}

func announceRestart(ctx context.Context, b *bot.Bot, key conversation.Key, previous conversation.RecoveryProgress) (acknowledgedProgress, error) {
	var progress acknowledgedProgress
	previous, formatting := decodeProgressReceipt(previous)
	_, err := conversation.PublishRecoveryProgress(ctx, previous, timestampProgressLine(conversation.RestartProgressWithVersion(turnprogress.BuildVersion(ctx))),
		func(ctx context.Context, messageID, text string) (conversation.RecoveryProgress, error) {
			id := 0
			var style progressFormatting
			if messageID != "" {
				var err error
				id, err = strconv.Atoi(messageID)
				if err != nil || id <= 0 || utf16Units(text) > turnProgressMaxUTF16 {
					return conversation.RecoveryProgress{}, conversation.ErrProgressUnavailable
				}
				style = formatting
			}
			receipt, err := sendShutdownProgress(ctx, b, key, id, text, style)
			progress = receipt
			return recoveryReceipt(receipt), err
		}, func(err error) bool {
			return canFallbackProgressEdit(err) || err == errTelegramUnconfirmed
		})
	return progress, err
}
