package telegram

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

// A user intentionally forwarding a photo is still sending a top-level photo.
// Automatic forwards and messages originating from bots remain excluded here.
func visualMessageSender(m *models.Message) bool {
	return humanSender(m) && !m.IsAutomaticForward && m.ViaBot == nil && m.SenderBusinessBot == nil && !m.IsFromOffline
}

// Resolve only the reply explicitly carried by this update. This does not
// restore older conversation history after /new, follow message links, or
// look up anything across chat/topic boundaries.
func replyPhoto(m *models.Message, key conversation.Key, userID int64) *attachment {
	if !visualMessageSender(m) || m.From.ID != userID || m.ForwardOrigin != nil || m.ExternalReply != nil {
		return nil
	}
	target := m.ReplyToMessage
	if !visualMessageSender(target) || target.ID >= m.ID || target.From.ID != userID || messageKey(target) != key {
		return nil
	}
	if photo := messageAttachment(target); photo != nil && photo.kind == "photo" {
		return photo
	}
	return nil
}

// receiveVisualPhoto admits a complete, authorized Telegram download to the
// shared image store, not the ordinary attachment staging directory.
func (m *mediaTransport) receiveVisualPhoto(ctx context.Context, b *bot.Bot, a *attachment) (string, error) {
	if a == nil || a.kind != "photo" {
		return "", vision.ErrInvalidImage
	}
	return m.receiveVisualImage(ctx, b, a)
}

func (m *mediaTransport) receiveVisualImage(ctx context.Context, b *bot.Bot, a *attachment) (string, error) {
	if m == nil || m.images == nil {
		return "", vision.ErrImageStoreUnavailable
	}
	var id string
	err := m.download(ctx, b, a, maxDownloadBytes, func(ctx context.Context, body io.Reader, size int64, _ string) error {
		data, err := io.ReadAll(io.LimitReader(body, maxDownloadBytes+1))
		if err != nil || ctx.Err() != nil {
			return errReceiveMedia
		}
		if len(data) > maxDownloadBytes {
			return vision.ErrSourceSafetyLimit
		}
		if size > 0 && int64(len(data)) != size {
			return errReceiveMedia
		}
		id, err = m.images.Put(ctx, bytes.NewReader(data))
		return err
	})
	if errors.Is(err, errMediaDownloadLimit) {
		return "", vision.ErrSourceSafetyLimit
	}
	if err != nil {
		return "", err
	}
	return id, nil
}
