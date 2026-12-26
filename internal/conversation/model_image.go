package conversation

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"flashclaw/internal/vision"
)

type imageStoreKey struct{}
type imageReplayOnlyKey struct{}
type scopedImageReferencesKey struct{}

// WithImageStore provides the turn's store for resolving typed image references.
func WithImageStore(ctx context.Context, images vision.Storage) context.Context {
	if images == nil {
		return ctx
	}
	return context.WithValue(ctx, imageStoreKey{}, images)
}

// ImageStore returns the image catalog bound to the current request.
func ImageStore(ctx context.Context) vision.Storage {
	images, _ := ctx.Value(imageStoreKey{}).(vision.Storage)
	return images
}

func imageReplayOnly(ctx context.Context) bool {
	replayOnly, _ := ctx.Value(imageReplayOnlyKey{}).(bool)
	return replayOnly
}

// WithImageReplayOnly allows typed image resolution without binding image tools.
// The restriction persists when a session helper binds the image store.
func WithImageReplayOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, imageReplayOnlyKey{}, true)
}

// WithScopedImageReferences labels attachments for a scoped conversation and
// requires the transport to bind any image tools explicitly.
func WithScopedImageReferences(ctx context.Context) context.Context {
	return context.WithValue(ctx, scopedImageReferencesKey{}, true)
}

func scopedImageReferences(ctx context.Context) bool {
	scoped, _ := ctx.Value(scopedImageReferencesKey{}).(bool)
	return scoped
}

// ImageToolStore returns the catalog available for automatic image tool binding.
func ImageToolStore(ctx context.Context) vision.Storage {
	if imageReplayOnly(ctx) || scopedImageReferences(ctx) {
		return nil
	}
	return ImageStore(ctx)
}

// ImageRetrievalTool is the shared name of the registered image lookup tool.
const ImageRetrievalTool = "get_image"

func ParseImageToolArguments(args string) (string, error) {
	var input struct {
		ID string `json:"image_id"`
	}
	if jsonv2.Unmarshal([]byte(args), &input, jsonv2.RejectUnknownMembers(true)) != nil {
		return "", fmt.Errorf("get_image: expected a JSON object with a string image_id: %w", vision.ErrInvalidID)
	}
	if !vision.IsID(input.ID) {
		return "", fmt.Errorf("get_image: %w: %.128q; pass the bare ID (40 lowercase hexadecimal characters followed by .jpg, .png, .gif or .webp), without image://; for a local file call import_image first", vision.ErrInvalidID, input.ID)
	}
	return input.ID, nil
}

// ImageToolResult is the durable success marker for a validated ID.
func ImageToolResult(id string) string {
	return `{"image_id":"` + id + `","image_ref":"image://` + id + `"}`
}

func ImageToolLabel(id string) string { return "Image retrieved by get_image: image://" + id }

// legacyRetrievedImageID recognizes an accepted lookup's exact success marker.
func (c RecordedToolCall) legacyRetrievedImageID() string {
	if c.Name != ImageRetrievalTool || c.Result == nil {
		return ""
	}
	id, err := ParseImageToolArguments(c.Arguments)
	if err != nil || *c.Result != ImageToolResult(id) {
		return ""
	}
	return id
}

func (c RecordedToolCall) retrievedImageIDs() []string {
	if len(c.ImageIDs) != 0 {
		return c.ImageIDs
	}
	if id := c.legacyRetrievedImageID(); id != "" {
		return []string{id}
	}
	return nil
}

// RetrievedImageIDs returns successful saved lookups in tool execution order.
func (turn StoredTurn) RetrievedImageIDs() []string {
	var ids []string
	for _, round := range turn.ToolRounds {
		for _, call := range round.Calls {
			ids = append(ids, call.retrievedImageIDs()...)
		}
	}
	return ids
}

// ValidateImageIDs checks typed attachment references without resolving them.
func ValidateImageIDs(ids []string) error {
	for _, id := range ids {
		if !vision.IsID(id) {
			return vision.ErrInvalidID
		}
	}
	return nil
}

type imageGroupKey struct{}

func (s *Session) ReplyWithTelegramImageGroup(ctx context.Context, caption string, ids []string, groupID string, images vision.Storage) (string, error) {
	return s.ReplyWithImageIDs(context.WithValue(ctx, imageGroupKey{}, groupID), caption, ids, images)
}

// ReplyWithTelegramMediaGroup preserves complete runtime-generated mixed media metadata.
func (s *Session) ReplyWithTelegramMediaGroup(ctx context.Context, metadata string, ids []string, groupID string, images vision.Storage) (string, error) {
	if len(ids) == 0 {
		return s.ReplyWithAttachmentMetadata(ctx, metadata)
	}
	if err := ValidateImageIDs(ids); err != nil {
		return "", err
	}
	if images == nil {
		return "", vision.ErrImageStoreUnavailable
	}
	ctx = context.WithValue(WithImageStore(ctx, images), imageGroupKey{}, groupID)
	return s.reply(ctx, metadata, metadata, slices.Clone(ids))
}

// ReplyWithImageID attaches a single image from the instance store.
func (s *Session) ReplyWithImageID(ctx context.Context, caption, id string, images vision.Storage) (string, error) {
	return s.ReplyWithImageIDs(ctx, caption, []string{id}, images)
}

// ReplyWithImageIDs submits one user message with ordered typed attachments.
func (s *Session) ReplyWithImageIDs(ctx context.Context, caption string, ids []string, images vision.Storage) (string, error) {
	if len(ids) == 0 {
		return s.Reply(ctx, caption)
	}
	if err := ValidateImageIDs(ids); err != nil {
		return "", err
	}
	if images == nil {
		return "", vision.ErrImageStoreUnavailable
	}
	caption = strings.TrimSpace(caption)
	return s.reply(WithImageStore(ctx, images), caption, caption, slices.Clone(ids))
}

// TakeModelImages resolves typed references for this call, once per ID,
// leaving transcript messages and persisted records unchanged. Callers reuse
// the returned image parts across transport continuations of the same call.
func TakeModelImages(ctx context.Context, messages []Message) (map[int][]vision.ModelImage, error) {
	images := ImageStore(ctx)
	var parts map[int][]vision.ModelImage
	var cache map[string]vision.ModelImage
	for index, message := range messages {
		if len(message.ImageIDs) == 0 {
			continue
		}
		if message.Role != "user" || message.ToolRound != nil {
			return nil, errors.New("image requires a user message")
		}
		if images == nil {
			return nil, vision.ErrImageStoreUnavailable
		}
		if parts == nil {
			parts = make(map[int][]vision.ModelImage)
			cache = make(map[string]vision.ModelImage)
		}
		for _, id := range message.ImageIDs {
			part, ok := cache[id]
			if !ok {
				endAttachment := observeTurnPhase(ctx, TurnAttachment)
				img, err := images.Get(ctx, id)
				if err != nil {
					endAttachment()
					return nil, err
				}
				part = img.ForModel()
				endAttachment()
				cache[id] = part
			}
			parts[index] = append(parts[index], part)
		}
	}
	return parts, nil
}
