package feishu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/vision"
)

func TestFeishuRegisteredImageLookup(t *testing.T) {
	center := color.NRGBA{R: 89, G: 114, B: 217, A: 255}
	img := image.NewNRGBA(image.Rect(0, 0, 3, 3))
	img.SetNRGBA(1, 1, center)
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))

	for _, tc := range []struct {
		name, foreign, reject string
		group, unavailable    bool
	}{
		{name: "private"},
		{name: "group", group: true},
		{name: "other chat", group: true, foreign: "chat"},
		{name: "other app", group: true, foreign: "app"},
		{name: "other sender scope", group: true, foreign: "sender"},
		{name: "Telegram", group: true, foreign: "Telegram"},
		{name: "raw path", group: true, foreign: "path"},
		{name: "unlisted group", group: true, reject: "chat"},
		{name: "unconfigured sender", group: true, reject: "sender"},
		{name: "unstructured mention", group: true, reject: "mention"},
		{name: "wrong event app", group: true, reject: "app"},
		{name: "unavailable store", group: true, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			history := testHistory(t, fixtureConfig)
			writer := history.writer
			root := filepath.Join(t.TempDir(), "feishu-images")
			evt := fixtureEvent(t)
			if tc.group {
				fixtureGroup(evt.Event.Message)
			}
			scope := scopeFor(fixtureConfig, incoming{chat: value(evt.Event.Message.ChatId), group: tc.group})
			key, err := writer.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			catalog, identity, err := writer.FeishuImageCatalog(ctx, key, scope)
			require.NoError(t, err)
			scopedRoot := filepath.Join(root, identity)
			seed := func(dir string, catalog vision.Catalog) string {
				t.Helper()
				require.NoError(t, os.MkdirAll(dir, 0700))
				id, err := vision.NewStore(dir, catalog).Put(ctx, bytes.NewReader(encoded.Bytes()))
				require.NoError(t, err)
				return id
			}
			var requested string
			switch tc.foreign {
			case "Telegram":
				requested = seed(filepath.Join(t.TempDir(), "telegram-images"), writer)
			case "chat", "app", "sender":
				other := scope
				switch tc.foreign {
				case "chat":
					other.ChatID = "oc_other"
				case "app":
					other.AppID = "cli_other"
				case "sender":
					other.UserOpenID = "ou_other"
				}
				_, _, err := writer.FeishuImageCatalog(ctx, key, other)
				require.Error(t, err)
				otherKey, err := writer.ResolveFeishuKey(ctx, other)
				require.NoError(t, err)
				otherCatalog, otherIdentity, err := writer.FeishuImageCatalog(ctx, otherKey, other)
				require.NoError(t, err)
				requested = seed(filepath.Join(root, otherIdentity), otherCatalog)
			case "path":
				id := seed(scopedRoot, catalog)
				requested = filepath.Join(scopedRoot, "image", id[:2], id)
			default:
				if !tc.unavailable {
					// The group fixture is seeded directly into its own catalog.
					requested = seed(scopedRoot, catalog)
				}
			}
			if tc.foreign != "" {
				// A valid but empty destination store must never resolve elsewhere.
				require.NoError(t, os.MkdirAll(scopedRoot, 0700))
			}

			switch tc.reject {
			case "chat":
				evt.Event.Message.ChatId = new("oc_unlisted")
			case "sender":
				evt.Event.Sender.SenderId.OpenId = new("ou_other")
			case "mention":
				evt.Event.Message.Mentions = nil
			case "app":
				evt.EventV2Base.Header.AppID = "cli_other"
			}

			var requests, lookups, pixels, replies, notices int
			main, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture-main", "synthetic", "Describe the center pixel.",
				&http.Client{Transport: imageTestTransport(func(r *http.Request) (*http.Response, error) {
					requests++
					var req struct {
						Tools []struct {
							Function struct {
								Name       string
								Parameters json.RawMessage
							}
						}
						Messages []struct {
							Role    string
							Content json.RawMessage
						}
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						return nil, err
					}
					answer := "Text reply"
					if tc.unavailable {
						if assert.Len(t, req.Tools, 3) {
							assert.Equal(t, "query_shell", req.Tools[0].Function.Name)
							assert.Equal(t, "do_nothing", req.Tools[1].Function.Name)
							assert.Equal(t, "wait_for", req.Tools[2].Function.Name)
						}
					} else if assert.Len(t, req.Tools, 4) {
						assert.Equal(t, "query_shell", req.Tools[0].Function.Name)
						assert.Equal(t, "do_nothing", req.Tools[1].Function.Name)
						tool := req.Tools[2].Function
						assert.Equal(t, conversation.ImageRetrievalTool, tool.Name)
						assert.JSONEq(t, `{"type":"object","additionalProperties":false,"properties":{"image_id":{"type":"string","pattern":"^[0-9a-f]{40}\\.(jpg|png|gif|webp)$"}},"required":["image_id"]}`, string(tool.Parameters))
						assert.Equal(t, "wait_for", req.Tools[3].Function.Name)
					}
					if !tc.unavailable && requests == 1 {
						lookups++
						args := fmt.Sprintf(`{"image_id":%q}`, requested)
						return imageLookupResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_lookup","type":"function","function":{"name":"get_image","arguments":%q}}]}}]}`, args)), nil
					}
					for _, message := range req.Messages {
						if message.Role == "tool" {
							assert.Equal(t, fmt.Sprintf("%q", conversation.ImageToolResult(requested)), string(message.Content))
						}
						var parts []struct {
							Type string
							URL  struct{ URL string } `json:"image_url"`
						}
						if json.Unmarshal(message.Content, &parts) != nil {
							continue
						}
						for _, part := range parts {
							if part.Type != "image_url" {
								continue
							}
							data, ok := strings.CutPrefix(part.URL.URL, "data:image/png;base64,")
							if !ok {
								return nil, fmt.Errorf("missing PNG data URL in lookup continuation")
							}
							raw, err := base64.StdEncoding.DecodeString(data)
							if err != nil {
								return nil, err
							}
							decoded, err := png.Decode(bytes.NewReader(raw))
							if err != nil {
								return nil, err
							}
							if assert.Equal(t, center, color.NRGBAModel.Convert(decoded.At(1, 1))) {
								answer = "Center RGB is 89,114,217"
							}
							assert.Equal(t, "user", message.Role)
							assert.Contains(t, string(message.Content), conversation.ImageToolLabel(requested))
							pixels++
						}
					}
					return imageLookupResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, answer)), nil
				})})
			require.NoError(t, err)

			b := bot{cfg: fixtureConfig, history: history, imageRoot: root, model: main, logger: zap.NewNop(),
				reply: func(_ context.Context, in incoming, post string) error {
					replies++
					assert.Equal(t, scope.ChatID, in.chat)
					assert.Equal(t, "om_first", in.id)
					answer := "Center RGB is 89,114,217"
					if tc.unavailable {
						answer = "Text reply"
					}
					assert.Equal(t, richText(answer), post)
					return nil
				},
				notice: func(_ context.Context, in incoming, _ string) error {
					notices++
					assert.Equal(t, scope.ChatID, in.chat)
					assert.Equal(t, "om_first", in.id)
					return nil
				},
			}
			q := newInbox(ctx, b.cfg, b.turn)
			defer q.close()
			require.NoError(t, b.receiver(q)(ctx, evt))
			q.workers.Wait()

			switch {
			case tc.reject != "":
				assert.Zero(t, requests)
				assert.Zero(t, lookups)
				assert.Zero(t, replies)
				assert.Zero(t, notices)
				record, err := catalog.ImageRecord(ctx, requested)
				require.NoError(t, err)
				assert.Zero(t, record.UseCount)
			case tc.foreign != "":
				assert.Equal(t, 1, requests)
				assert.Equal(t, 1, lookups)
				assert.Zero(t, replies)
				assert.Zero(t, pixels)
				assert.Equal(t, 1, notices)
				turns, err := writer.OldestTurns(ctx, key, 0, math.MaxInt64, 10)
				require.NoError(t, err)
				require.Len(t, turns, 1)
				assert.Empty(t, turns[0].RetrievedImageIDs())
				require.Len(t, turns[0].ToolRounds, 1)
				require.Len(t, turns[0].ToolRounds[0].Calls, 1)
				result := turns[0].ToolRounds[0].Calls[0].Result
				require.NotNil(t, result)
				expected := vision.ErrImageNotFound
				if tc.foreign == "path" {
					expected = vision.ErrInvalidID
				}
				assert.JSONEq(t, fmt.Sprintf(`{"error":%q}`, expected.Error()), *result)
			case tc.unavailable:
				assert.Equal(t, 1, requests)
				assert.Zero(t, lookups)
				assert.Equal(t, 1, replies)
				assert.Zero(t, notices)
				_, err := os.Lstat(root)
				assert.ErrorIs(t, err, os.ErrNotExist)
			default:
				assert.Equal(t, 2, requests)
				assert.Equal(t, 1, lookups)
				assert.Equal(t, 1, pixels)
				assert.Equal(t, 1, replies)
				assert.Zero(t, notices)
				record, err := catalog.ImageRecord(ctx, requested)
				require.NoError(t, err)
				assert.EqualValues(t, 1, record.UseCount)
				turns, err := writer.OldestTurns(ctx, key, 0, math.MaxInt64, 10)
				require.NoError(t, err)
				require.Len(t, turns, 1)
				assert.Equal(t, []string{requested}, turns[0].RetrievedImageIDs())
			}
		})
	}
}

func imageLookupResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body))}
}
