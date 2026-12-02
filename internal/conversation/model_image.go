package conversation

import (
	"context"
	"errors"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

type modelImageKey struct{}
type imageStoreKey struct{}

// WithImageStore provides the instance-wide store to the model request.
func WithImageStore(ctx context.Context, images *vision.Store) context.Context {
	if images == nil {
		return ctx
	}
	return context.WithValue(ctx, imageStoreKey{}, images)
}

// ImageStore returns the instance-wide catalog bound to the current request.
func ImageStore(ctx context.Context) *vision.Store {
	images, _ := ctx.Value(imageStoreKey{}).(*vision.Store)
	return images
}

// InitialImageID parses only the first line of a typed initial attachment.
// Callers must not treat arbitrary raw dialogue as an attachment.
func InitialImageID(input string) string {
	line, _, _ := strings.Cut(input, "\n")
	id, ok := strings.CutPrefix(line, "image://")
	if !ok {
		return ""
	}
	return id
}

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
	return s.reply(ctx, caption, stored, func(context.Context) (vision.Image, error) { return img, nil }, "")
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
	return s.reply(WithImageStore(ctx, images), caption, stored, nil, id)
}

func withoutModelImage(ctx context.Context) context.Context {
	if _, ok := ctx.Value(modelImageKey{}).(vision.Image); ok {
		return context.WithValue(ctx, modelImageKey{}, struct{}{})
	}
	return ctx
}

// TakeModelImageURLs resolves typed references for this call, once per ID,
// leaving transcript messages and persisted records unchanged. Callers reuse
// the returned URLs across transport continuations of the same call.
func TakeModelImageURLs(ctx context.Context, messages []Message) (context.Context, map[int][]string, error) {
	images := ImageStore(ctx)
	legacy, hasLegacy := ctx.Value(modelImageKey{}).(vision.Image)
	ctx = withoutModelImage(ctx)
	var urls map[int][]string
	var cache map[string]string
	for index, message := range messages {
		if message.ImageID == "" {
			continue
		}
		if message.Role != "user" || message.ToolRound != nil {
			return ctx, nil, errors.New("image requires a user message")
		}
		if images == nil {
			return ctx, nil, vision.ErrImageStoreUnavailable
		}
		if urls == nil {
			urls = make(map[int][]string)
			cache = make(map[string]string)
		}
		url := cache[message.ImageID]
		if url == "" {
			img, err := images.Get(ctx, message.ImageID)
			if err != nil {
				return ctx, nil, err
			}
			url = img.DataURL()
			cache[message.ImageID] = url
		}
		urls[index] = append(urls[index], url)
	}
	if hasLegacy {
		n := len(messages)
		if n == 0 || messages[n-1].Role != "user" || messages[n-1].ToolRound != nil {
			return ctx, nil, errors.New("image requires a current user message")
		}
		url := legacy.DataURL()
		if url == "" {
			return ctx, nil, vision.ErrInvalidImage
		}
		if urls == nil {
			urls = make(map[int][]string)
		}
		urls[n-1] = append(urls[n-1], url)
	}
	return ctx, urls, nil
}

// TakeModelImageURL is a compatibility helper for single-image callers.
func TakeModelImageURL(ctx context.Context, messages []Message) (context.Context, string, error) {
	ctx, urls, err := TakeModelImageURLs(ctx, messages)
	if err != nil {
		return ctx, "", err
	}
	if current := urls[len(messages)-1]; len(current) != 0 {
		return ctx, current[0], nil
	}
	return ctx, "", nil
}
