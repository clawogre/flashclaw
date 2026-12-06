package feishu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

func TestFeishuTickerWorkspaceTools(t *testing.T) {
	for _, tc := range []struct {
		name, chat, kind string
		revoke           bool
	}{
		{name: "private", chat: "oc_private", kind: "p2p"},
		{name: "group", chat: "oc_group", kind: "group"},
		{name: "revoked after claim", chat: "oc_group", kind: "group", revoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, reader := openTickerFixture(t)
			history := NewHistory(store, fixtureConfig, zap.NewNop())
			scope := sqlite.FeishuScope{AppID: fixtureConfig.AppID, UserOpenID: fixtureConfig.UserOpenID, ChatID: tc.chat, ChatKind: tc.kind}
			mapping := setTickerFixture(t, store, scope, tickerHandoffDue)
			fireHandoffFixture(t, store, mapping)
			root := filepath.Join(t.TempDir(), "images")
			workspace := t.TempDir()
			const read = `{"path":"media/inbound/fixture.txt"}`
			const imageArgs = `{"path":"media/inbound/fixture.png"}`
			const blockedWrite = `{"path":"blocked.txt","content":"blocked","create":true}`
			const final = "Synthetic timer finished"
			file := filepath.Join(workspace, "media/inbound/fixture.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
			require.NoError(t, os.WriteFile(file, []byte("original"), 0600))
			pixel := color.NRGBA{R: 32, G: 64, B: 128, A: 255}
			img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
			img.SetNRGBA(0, 0, pixel)
			var encoded bytes.Buffer
			require.NoError(t, png.Encode(&encoded, img))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, "media/inbound/fixture.png"), encoded.Bytes(), 0600))

			var requests, posts int
			var originalVersion, updatedVersion, imageID string
			provider, err := model.NewOpenAI("https://model.example.invalid/v1", "fixture", "synthetic", "Fixture prompt",
				&http.Client{Transport: skillTransport(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()
					var wire struct {
						Tools    []struct{ Function tools.Definition }
						Messages []struct {
							Role    string
							Content json.RawMessage
						}
					}
					if err := json.NewDecoder(req.Body).Decode(&wire); err != nil {
						return nil, err
					}
					requests++
					var names []string
					for _, tool := range wire.Tools {
						names = append(names, tool.Function.Name)
					}
					assert.ElementsMatch(t, []string{"load_skill", "read_file", "write_file", "do_nothing", "get_image", "import_image", "manage_ticker"}, names)
					if !assert.NotEmpty(t, wire.Messages) {
						return nil, errors.New("missing fixture messages")
					}
					last := wire.Messages[len(wire.Messages)-1]
					call := func(name, args string) (*http.Response, error) {
						return tickerFixtureResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, requests, name, args)), nil
					}
					finish := func() (*http.Response, error) {
						return tickerFixtureResponse(fmt.Sprintf(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}]}`, final)), nil
					}
					if requests == 1 {
						assert.Equal(t, "user", last.Role)
						assert.Contains(t, string(last.Content), "platform-generated")
						state, err := store.LoadContext(req.Context(), mapping.Key)
						assert.NoError(t, err)
						assert.Positive(t, state.LastID)
						if tc.revoke {
							history.cfg.GroupChatIDs = nil
						}
						return call("read_file", read)
					}

					if !tc.revoke && requests == 7 {
						checkTickerLookupPixel(t, last.Role, last.Content, imageID, pixel)
						return finish()
					}

					var output string
					if !assert.Equal(t, "tool", last.Role) || json.Unmarshal(last.Content, &output) != nil {
						return nil, errors.New("missing fixture tool result")
					}
					var result struct {
						fileToolResult
						ImageID string `json:"image_id"`
					}
					if err := json.Unmarshal([]byte(output), &result); err != nil {
						return nil, err
					}
					if tc.revoke {
						switch requests {
						case 2:
							assert.Equal(t, "file tool authorization unavailable in Feishu", result.Error)
							assert.Empty(t, result.Content)
							return call("write_file", blockedWrite)
						case 3:
							assert.Equal(t, "file tool authorization unavailable in Feishu", result.Error)
							return call("import_image", imageArgs)
						case 4:
							assert.Equal(t, "image_store_unavailable", result.Error)
							return finish()
						}
					}
					write := func(content string) (*http.Response, error) {
						return call("write_file", fmt.Sprintf(`{"path":"media/inbound/fixture.txt","content":%q,"overwrite":true,"expected_version":%q}`, content, originalVersion))
					}
					switch requests {
					case 2:
						assert.Equal(t, "original", result.Content)
						assert.Regexp(t, `^[0-9a-f]{8}$`, result.Version)
						originalVersion = result.Version
						return write("updated")
					case 3:
						assert.Empty(t, result.Error)
						assert.Regexp(t, `^[0-9a-f]{8}$`, result.Version)
						assert.NotEqual(t, originalVersion, result.Version)
						updatedVersion = result.Version
						return write("stale")
					case 4:
						assert.Contains(t, result.Error, "write conflict")
						return call("read_file", read)
					case 5:
						assert.Equal(t, "updated", result.Content)
						assert.Equal(t, updatedVersion, result.Version)
						return call("import_image", imageArgs)
					case 6:
						assert.Empty(t, result.Error)
						assert.Regexp(t, `^[0-9a-f]{40}\.png$`, result.ImageID)
						imageID = result.ImageID
						for _, message := range wire.Messages {
							assert.NotContains(t, string(message.Content), "data:image/")
						}
						return call("get_image", fmt.Sprintf(`{"image_id":%q}`, imageID))
					default:
						return nil, fmt.Errorf("unexpected fixture request %d", requests)
					}
				})})
			require.NoError(t, err)

			api := lark.NewClient("cli_ticker_workspace", "synthetic", lark.WithOpenBaseUrl("https://feishu.example.invalid"),
				lark.WithLogger(quietSDK{}), lark.WithHttpClient(sdkHTTPFunc(func(*http.Request) (*http.Response, error) {
					t.Error("timer used the Feishu inbound image transport")
					return nil, errors.New("unexpected Feishu request")
				})))
			b := bot{
				cfg: fixtureConfig, history: history, logger: zap.NewNop(), imageRoot: root,
				registry: tools.NewWithData(workspace, t.TempDir()),
				images:   &imageIngress{api: api, slots: make(chan struct{}, 1)},
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					turn := tools.ForTurn(ctx, nil)
					assert.Contains(t, turn.Execute(ctx, "read_file", read).Output, "authorization unavailable")
					assert.Contains(t, turn.Execute(ctx, "write_file", blockedWrite).Output, "authorization unavailable")
					assert.JSONEq(t, `{"error":"image_store_unavailable"}`, turn.Execute(ctx, "import_image", imageArgs).Output)
					_, err := os.Lstat(root)
					assert.ErrorIs(t, err, os.ErrNotExist)
					return provider.Complete(ctx, messages)
				}),
				reply: func(context.Context, incoming, string) error {
					t.Error("timer sent an inbound reply")
					return nil
				},
				timerPost: func(_ context.Context, chat, id, content string) error {
					posts++
					assert.Equal(t, scope.ChatID, chat)
					assert.NotEmpty(t, id)
					assert.Equal(t, richText(final), content)
					return nil
				},
			}
			b.timerTurn(ctx, tickerWake{mapping: mapping})
			assert.Empty(t, readTickerFixtureEvents(t, reader, mapping))
			_, err = os.Lstat(filepath.Join(workspace, "blocked.txt"))
			assert.ErrorIs(t, err, os.ErrNotExist)
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			if tc.revoke {
				assert.Equal(t, 4, requests)
				assert.Zero(t, posts)
				assert.Equal(t, "original", string(content))
				_, err := os.Lstat(root)
				assert.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			assert.Equal(t, 7, requests)
			assert.Equal(t, 1, posts)
			assert.Equal(t, "updated", string(content))
			require.NotEmpty(t, imageID)
			catalog, identity, err := store.FeishuImageCatalog(ctx, mapping.Key, scope)
			require.NoError(t, err)
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, identity, entries[0].Name())
			record, err := catalog.ImageRecord(ctx, imageID)
			require.NoError(t, err)
			assert.EqualValues(t, 1, record.UseCount)

			other := scope
			other.ChatID, other.ChatKind = "oc_other", "p2p"
			otherKey, err := store.ResolveFeishuKey(ctx, other)
			require.NoError(t, err)
			images, _, err := b.scopedImages(ctx, otherKey, other, true)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NotNil(t, images)
			var silent string
			lookup := tools.ForTurn(b.turnTools(ctx, images, &silent), nil).Execute(ctx, "get_image", fmt.Sprintf(`{"image_id":%q}`, imageID))
			assert.ErrorIs(t, lookup.Err, vision.ErrImageNotFound)
			assert.Nil(t, lookup.Image)
		})
	}
}

func checkTickerLookupPixel(t *testing.T, role string, content json.RawMessage, id string, want color.NRGBA) {
	t.Helper()
	assert.Equal(t, "user", role)
	assert.Contains(t, string(content), conversation.ImageToolLabel(id))
	var parts []struct {
		Type string
		URL  struct{ URL string } `json:"image_url"`
	}
	if !assert.NoError(t, json.Unmarshal(content, &parts)) {
		return
	}
	for _, part := range parts {
		if part.Type != "image_url" {
			continue
		}
		data, ok := strings.CutPrefix(part.URL.URL, "data:image/png;base64,")
		if !assert.True(t, ok) {
			return
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if !assert.NoError(t, err) {
			return
		}
		decoded, err := png.Decode(bytes.NewReader(raw))
		if assert.NoError(t, err) {
			assert.Equal(t, want, color.NRGBAModel.Convert(decoded.At(0, 0)))
		}
		return
	}
	t.Error("missing image lookup pixels")
}
