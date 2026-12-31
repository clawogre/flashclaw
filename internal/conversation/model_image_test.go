package conversation

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/vision"
)

// A single-image catalog lets this in-package session test use the real store
// without importing the SQLite adapter, which depends on conversation.
type sessionImageCatalog struct{ record vision.ContentRecord }

func (c *sessionImageCatalog) RegisterContent(_ context.Context, record vision.ContentRecord) error {
	c.record = record
	return nil
}

func (c *sessionImageCatalog) LookupContent(_ context.Context, id string) (vision.ContentRecord, error) {
	if c.record.ID() != id {
		return vision.ContentRecord{}, vision.ErrImageNotFound
	}
	return c.record, nil
}

func TestSessionImageReferencesKeepPixelsOutOfText(t *testing.T) {
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 8, 8))))
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer root.Close()
	images := vision.NewScopedStore(root, nil, new(sessionImageCatalog))
	id, err := images.Put(t.Context(), &data)
	require.NoError(t, err)
	img, err := images.Get(t.Context(), id)
	require.NoError(t, err)
	for _, tc := range []struct{ name, caption string }{{"photo only", ""}, {"caption", "Caption for the photo"}} {
		t.Run(tc.name, func(t *testing.T) {
			history := new(fakeHistory)
			past := Turn{User: strings.Repeat("雪", contextTokenBudget+1), Assistant: "old answer"}
			history.seed(past, "answered")
			var completions, summaries int
			provider := compactionImageModel{
				modelFunc: func(ctx context.Context, messages []Message) (string, error) {
					completions++
					parts, err := TakeModelImages(ctx, messages)
					require.NoError(t, err)
					for _, m := range messages {
						require.NotContains(t, m.Content, img.DataURL())
					}
					last := len(messages) - 1
					if completions == 1 {
						require.Equal(t, 1, summaries)
						require.Equal(t, tc.caption, messages[last].Content)
						require.Equal(t, []string{id}, messages[last].ImageIDs)
						require.Equal(t, []vision.ModelImage{img.ForModel()}, parts[last])
						require.Equal(t, tc.caption, history.turns[1].User)
						require.Equal(t, []string{id}, history.turns[1].ImageIDs)
					} else {
						require.Equal(t, "next turn", messages[last].Content)
						require.Empty(t, parts[last], "the historical image must not be attached to the new input")
						require.Len(t, parts, 1)
					}
					return "A synthetic description of a photo", nil
				},
				summarize: func(_ context.Context, raw string) (string, error) {
					summaries++
					turns := decodeTranscript(t, raw).Turns
					require.Len(t, turns, 1)
					require.Equal(t, past, turns[0].Turn)
					require.Empty(t, turns[0].ImageIDs)
					return "short summary", nil
				}, summarizeImages: func(_ context.Context, raw string, ids []string) (string, error) {
					summaries++
					require.NotContains(t, raw, img.DataURL())
					require.Equal(t, []string{id}, ids)
					return "brief photo summary", nil
				}}
			session := New(provider, history, Key{ChatID: 10, ThreadID: 4})
			ctx := WithImageStore(t.Context(), images)
			_, err := session.ReplyWithImageID(ctx, tc.caption, id, images)
			require.NoError(t, err)
			_, err = session.Reply(ctx, "next turn")
			require.NoError(t, err)
			_, err = session.Compact(ctx)
			require.NoError(t, err)
			require.Equal(t, []int{2, 2, 2, 2}, []int{completions, summaries, history.begins, history.finishes})
		})
	}
}

func TestSessionRejectsInvalidImageIDBeforeRecordingTurn(t *testing.T) {
	history := new(fakeHistory)
	sess := New(modelFunc(func(context.Context, []Message) (string, error) {
		t.Fatal("an invalid image ID reached the model")
		return "", nil
	}), history, Key{})
	_, err := sess.ReplyWithImageID(t.Context(), "caption", "invalid", nil)
	require.ErrorIs(t, err, vision.ErrInvalidID)
	require.Zero(t, history.begins)
}

func (h *fakeHistory) BeginGroupImageTurn(ctx context.Context, key Key, body, _ string, ids []string, group string) (int64, error) {
	id, err := h.BeginTurn(ctx, key, body)
	if err == nil {
		turn := &h.turns[len(h.turns)-1]
		turn.ImageIDs, turn.ImageGroupID = ids, group
	}
	return id, err
}
