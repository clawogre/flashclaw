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
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite/storetest"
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
		{name: "non-string image ID", group: true, foreign: "type"},
		{name: "unlisted group", group: true, reject: "chat"},
		{name: "unconfigured sender", group: true, reject: "sender"},
		{name: "unstructured mention", group: true, reject: "mention"},
		{name: "wrong event app", group: true, reject: "app"},
		{name: "unavailable store", group: true, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store, channels, _ := openTestStore(t, dir)
			evt := fixtureEvent(t)
			if tc.group {
				fixtureGroup(evt.Event.Message)
			}
			scope := scopeFor(fixtureConfig, incoming{chat: value(evt.Event.Message.ChatId), group: tc.group})
			session := bindFeishuFixture(t, channels, scope)
			seed := func(images vision.Storage) string {
				t.Helper()
				id, err := images.Put(ctx, bytes.NewReader(encoded.Bytes()))
				require.NoError(t, err)
				return id
			}
			if tc.unavailable {
				path := filepath.Join(dir, strconv.FormatInt(resolveFixtureScope(t, store, scope).ID(), 10))
				require.NoError(t, os.WriteFile(path, []byte("fixture obstruction"), 0600))
			}
			var requested string
			switch tc.foreign {
			case "Telegram":
				telegramKey := conversation.Key{ChatID: 42}
				requested = seed(storetest.Bind(t, channels, storetest.TelegramIdentity(telegramKey), telegramKey).Images)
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

				requested = seed(bindFeishuFixture(t, channels, other).Images)
			case "type":
				seed(session.Images)
			case "path":
				id := seed(session.Images)
				requested = filepath.Join(dir, "image", id[:2], id)
			default:
				if !tc.unavailable {
					// The group fixture is seeded directly into its own catalog.
					requested = seed(session.Images)
				}
			}
			if tc.foreign != "" && tc.foreign != "path" && tc.foreign != "type" {
				// Populate the local catalog with a different image so the model can
				// attempt a scoped lookup without making a foreign image available.
				var local bytes.Buffer
				require.NoError(t, png.Encode(&local, image.NewGray(image.Rect(0, 0, 2, 2))))
				id, err := session.Images.Put(ctx, &local)
				require.NoError(t, err)
				require.NotEqual(t, requested, id)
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
			var wireOutput string
			answer := "Center RGB is 89,114,217"
			if tc.foreign != "" {
				answer = "Unable to read the requested image"
			}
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
					replyText := "Unable to read the requested image"
					if assert.Len(t, req.Tools, 5) {
						assert.Equal(t, "query_shell", req.Tools[0].Function.Name)
						assert.Equal(t, "do_nothing", req.Tools[1].Function.Name)
						tool := req.Tools[2].Function
						assert.Equal(t, conversation.ImageRetrievalTool, tool.Name)
						assert.JSONEq(t, `{"type":"object","additionalProperties":false,"properties":{"image_id":{"type":"string","pattern":"^[0-9a-f]{40}\\.(jpg|png|gif|webp)$"}},"required":["image_id"]}`, string(tool.Parameters))
						assert.Equal(t, "wait_for", req.Tools[3].Function.Name)
						assert.Equal(t, "manage_ticker", req.Tools[4].Function.Name)
					}
					if requests == 1 {
						lookups++
						args := fmt.Sprintf(`{"image_id":%q}`, requested)
						if tc.foreign == "type" {
							args = `{"image_id":123}`
						}
						return imageLookupResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture_lookup","type":"function","function":{"name":"get_image","arguments":%q}}]}}]}`, args)), nil
					}
					for _, message := range req.Messages {
						if message.Role == "tool" {
							assert.NoError(t, json.Unmarshal(message.Content, &wireOutput))
							if tc.foreign == "" {
								assert.Equal(t, conversation.ImageToolResult(requested), wireOutput)
							}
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
								replyText = "Center RGB is 89,114,217"
							}
							assert.Equal(t, "user", message.Role)
							assert.Contains(t, string(message.Content), conversation.ImageToolLabel(requested))
							pixels++
						}
					}
					return imageLookupResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, replyText)), nil
				})})
			require.NoError(t, err)

			b := bot{cfg: fixtureConfig, storage: channels, model: main, logger: zap.NewNop(),
				reply: func(_ context.Context, in incoming, post string) error {
					replies++
					assert.Equal(t, scope.ChatID, in.chat)
					assert.Equal(t, "om_first", in.id)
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
				_, err := session.Images.Get(ctx, requested)
				require.NoError(t, err)
			case tc.foreign != "":
				assert.Equal(t, 2, requests)
				assert.Equal(t, 1, lookups)
				assert.Equal(t, 1, replies)
				assert.Zero(t, pixels)
				assert.Zero(t, notices)
				turns, err := session.History.OldestTurns(ctx, session.Key, 0, math.MaxInt64, 10)
				require.NoError(t, err)
				require.Len(t, turns, 1)
				assert.Empty(t, turns[0].RetrievedImageIDs())
				require.Len(t, turns[0].ToolRounds, 1)
				require.Len(t, turns[0].ToolRounds[0].Calls, 1)
				result := turns[0].ToolRounds[0].Calls[0].Result
				require.NotNil(t, result)
				expected := vision.ErrImageNotFound
				if tc.foreign == "path" || tc.foreign == "type" {
					expected = vision.ErrInvalidID
				}
				assert.Equal(t, wireOutput, *result)
				var failure struct{ Error string }
				require.NoError(t, json.Unmarshal([]byte(wireOutput), &failure))
				assert.Contains(t, failure.Error, expected.Error())
				if tc.foreign == "path" {
					assert.Contains(t, failure.Error, "import_image")
				} else if tc.foreign == "type" {
					assert.Contains(t, failure.Error, "string image_id")
				}
			case tc.unavailable:
				assert.Zero(t, requests)
				assert.Zero(t, lookups)
				assert.Zero(t, replies)
				assert.Zero(t, notices)
			default:
				assert.Equal(t, 2, requests)
				assert.Equal(t, 1, lookups)
				assert.Equal(t, 1, pixels)
				assert.Equal(t, 1, replies)
				assert.Zero(t, notices)
				_, err := session.Images.Get(ctx, requested)
				require.NoError(t, err)
				turns, err := session.History.OldestTurns(ctx, session.Key, 0, math.MaxInt64, 10)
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
