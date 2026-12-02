package conversation

import (
	"context"
	"errors"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

type modelImageKey struct{}

// WithModelImage attaches an image to a single Complete call, whose final
// message is the current user input. Set it only at the main model boundary,
// not on a context used for history, compaction or memory summarization.
func WithModelImage(ctx context.Context, image vision.Image) context.Context {
	return context.WithValue(ctx, modelImageKey{}, image)
}

const imageHistoryMarker = "User provided an image in this turn; its pixels are not retained in conversation history."

// ReplyWithImage supplies an already authorized normalized image to the current
// main model call. History stores only a marker and, when present, the caption.
func (s *Session) ReplyWithImage(ctx context.Context, caption string, img vision.Image) (string, error) {
	if !img.Valid() {
		return "", vision.ErrInvalidImage
	}
	caption = limit(strings.TrimSpace(caption))
	stored := imageHistoryMarker
	if caption != "" {
		stored = limit(stored + "\n\n" + caption)
	}
	return s.reply(ctx, caption, stored, func(context.Context) (vision.Image, error) { return img, nil })
}

// ReplyWithImageID keeps the durable reference in history and resolves its
// bytes only before building the current model request.
func (s *Session) ReplyWithImageID(ctx context.Context, caption, id string, images *vision.Store) (string, error) {
	if !vision.IsID(id) {
		return "", vision.ErrInvalidID
	}
	if images == nil {
		return "", vision.ErrImageStoreUnavailable
	}
	caption = limit(strings.TrimSpace(caption))
	stored := "image://" + id
	if caption != "" {
		stored += "\n\n" + caption
	}
	return s.reply(ctx, caption, stored, func(ctx context.Context) (vision.Image, error) {
		return images.Get(ctx, id)
	})
}

func withoutModelImage(ctx context.Context) context.Context {
	if _, ok := ctx.Value(modelImageKey{}).(vision.Image); ok {
		return context.WithValue(ctx, modelImageKey{}, struct{}{})
	}
	return ctx
}

// TakeModelImageURL returns the image for the final user message and a context
// that hides it from subsequent tool and storage callbacks. Providers must use
// the returned context throughout the call. Only the wire request retains it
// across this call's tool continuations.
func TakeModelImageURL(ctx context.Context, messages []Message) (context.Context, string, error) {
	img, ok := ctx.Value(modelImageKey{}).(vision.Image)
	if !ok {
		return ctx, "", nil
	}
	ctx = withoutModelImage(ctx)
	if n := len(messages); n == 0 || messages[n-1].Role != "user" || messages[n-1].ToolRound != nil {
		return ctx, "", errors.New("image requires a current user message")
	}
	if url := img.DataURL(); url != "" {
		return ctx, url, nil
	}
	return ctx, "", vision.ErrInvalidImage
}
