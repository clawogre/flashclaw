package telegram

import (
	"context"
	"errors"
	"io"

	"github.com/go-telegram/bot"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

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
