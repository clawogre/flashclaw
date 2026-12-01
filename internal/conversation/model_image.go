package conversation

import (
	"context"
	"errors"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

type modelImageKey struct{}

// WithModelImage attaches an image to a single Complete call, whose final
// message is the current user input. Set it only at the main model boundary,
// not on a context used for history, compaction or memory summarization.
func WithModelImage(ctx context.Context, image vision.Image) context.Context {
	return context.WithValue(ctx, modelImageKey{}, image)
}

// ModelImageURL returns the normalized image for the final user message. The
// caller may keep it in that same request's tool continuations, never in history.
func ModelImageURL(ctx context.Context, messages []Message) (string, error) {
	img, ok := ctx.Value(modelImageKey{}).(vision.Image)
	if !ok {
		return "", nil
	}
	if n := len(messages); n == 0 || messages[n-1].Role != "user" || messages[n-1].ToolRound != nil {
		return "", errors.New("image requires a current user message")
	}
	if url := img.DataURL(); url != "" {
		return url, nil
	}
	return "", vision.ErrInvalidImage
}
