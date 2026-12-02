package telegram

import (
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

// receiveVisualPhoto is exclusively for photos already authorized by the
// caller. It keeps the validated image in memory, not in attachment storage.
func (m *mediaTransport) receiveVisualPhoto(ctx context.Context, b *bot.Bot, a *attachment) (vision.Image, error) {
	if a == nil || a.kind != "photo" {
		return vision.Image{}, vision.ErrInvalidImage
	}
	var img vision.Image
	err := m.download(ctx, b, a, vision.MaxSourceBytes, func(ctx context.Context, body io.Reader, size int64, _ string) error {
		const readLimit = vision.MaxSourceBytes + 1
		bounded := &io.LimitedReader{R: body, N: readLimit}
		var err error
		img, err = vision.Read(bounded)
		if ctx.Err() != nil {
			return errReceiveMedia
		}
		if err != nil {
			return err
		}
		if size > 0 && readLimit-bounded.N != size {
			return errReceiveMedia
		}
		return nil
	})
	if errors.Is(err, errMediaDownloadLimit) {
		return vision.Image{}, vision.ErrImageLimit
	}
	if err != nil {
		return vision.Image{}, err
	}
	return img, nil
}
