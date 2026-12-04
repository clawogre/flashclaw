package conversation

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestSessionKeepsImageOutOfHistoryAndCompaction(t *testing.T) {
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewNRGBA(image.Rect(0, 0, 8, 8))))
	img, err := vision.Read(&data)
	require.NoError(t, err)
	url := img.DataURL()
	for _, tc := range []struct{ name, caption string }{{"photo only", ""}, {"caption", "Caption for the photo"}} {
		t.Run(tc.name, func(t *testing.T) {
			history := &fakeHistory{}
			// Force automatic compaction before the main model receives the photo.
			past := Turn{User: strings.Repeat("雪", contextTokenBudget+1), Assistant: "old answer"}
			history.seed(past)
			stored := imageHistoryMarker
			if tc.caption != "" {
				stored += "\n\n" + tc.caption
			}
			var completions, summaries int
			provider := summarizingModel{
				modelFunc: func(ctx context.Context, messages []Message) (string, error) {
					completions++
					cleanCtx, parts, err := TakeModelImages(ctx, messages)
					if err != nil {
						t.Fatal(err)
					}
					if _, imageAfterTake, err := TakeModelImages(cleanCtx, messages); len(imageAfterTake) != 0 || err != nil {
						t.Fatal("image remained readable from the downstream context")
					}
					for _, m := range messages {
						if strings.Contains(m.Content, url) {
							t.Fatal("image was sent as ordinary message text")
						}
					}
					switch completions {
					case 1:
						current := parts[len(messages)-1]
						if summaries != 1 || len(parts) != 1 || len(current) != 1 || current[0].DataURL() != url || !reflect.DeepEqual(messages[len(messages)-1], Message{Role: "user", Content: tc.caption}) {
							t.Fatal("first main model call did not get the photo and original caption after compaction")
						}
						if history.turns[1].User != stored {
							t.Fatal("current turn was not saved as text only")
						}
					case 2:
						if len(parts) != 0 || len(messages) < 3 || messages[len(messages)-3].Content != stored || messages[len(messages)-1].Content != "next turn" {
							t.Fatal("later turn did not get text-only photo history")
						}
					default:
						t.Fatal("unexpected model call")
					}
					return "A synthetic description of a photo", nil
				},
				summarize: func(ctx context.Context, raw string) (string, error) {
					summaries++
					if _, parts, err := TakeModelImages(ctx, nil); len(parts) != 0 || err != nil || strings.Contains(raw, url) {
						t.Fatal("summary was able to read the in-turn image")
					}
					transcript := decodeTranscript(t, raw)
					switch summaries {
					case 1:
						if len(transcript.Turns) != 1 || transcript.Turns[0].Turn != past {
							t.Fatal("automatic compaction should only see previous text")
						}
					case 2:
						if len(transcript.Turns) != 2 || transcript.Turns[0].User != stored {
							t.Fatal("manual compaction should see only photo metadata and reply text")
						}
					}
					return "short summary", nil
				},
			}
			sess := New(provider, history, Key{ChatID: 10, ThreadID: 4})
			if _, err := sess.ReplyWithImage(t.Context(), tc.caption, img); err != nil {
				t.Fatal(err)
			}
			// Even if a caller passes a previously decorated request context to a
			// normal reply, the Session must not silently send its image.
			if _, err := sess.Reply(WithModelImage(t.Context(), img), "next turn"); err != nil {
				t.Fatal(err)
			}
			if _, err := sess.Compact(WithModelImage(t.Context(), img)); err != nil {
				t.Fatal(err)
			}
			if completions != 2 || summaries != 2 || history.begins != 2 || history.finishes != 2 {
				t.Fatal("unexpected model or history count")
			}
		})
	}
}

func TestSessionRejectsEmptyImageBeforeRecordingTurn(t *testing.T) {
	history := &fakeHistory{}
	sess := New(modelFunc(func(context.Context, []Message) (string, error) {
		t.Fatal("an invalid image reached the model")
		return "", nil
	}), history, Key{})
	if _, err := sess.ReplyWithImage(t.Context(), "caption", vision.Image{}); !errors.Is(err, vision.ErrInvalidImage) || history.begins != 0 {
		t.Fatalf("invalid image was not rejected before creating a turn: %v", err)
	}
}
