package feishu

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

func TestFeishuScopedImageImport(t *testing.T) {
	center := color.NRGBA{R: 89, G: 114, B: 217, A: 255}
	img := image.NewNRGBA(image.Rect(0, 0, 3, 3))
	img.SetNRGBA(1, 1, center)
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, img))
	id := fmt.Sprintf("%x.png", sha1.Sum(encoded.Bytes()))

	for _, tc := range []struct {
		name, source, destination, reject, failure string
		group, absolute, plain, revoked            bool
	}{
		{name: "private relative"},
		{name: "private absolute", absolute: true},
		{name: "allowed group relative", group: true},
		{name: "allowed group absolute", group: true, absolute: true},
		{name: "wrong sender", reject: "sender"},
		{name: "unlisted group", group: true, reject: "chat"},
		{name: "authorization revoked before call", group: true, revoked: true, failure: "image_store_unavailable"},
		{name: "bad arguments", source: "args", failure: "invalid_path"},
		{name: "missing file", source: "missing", failure: "image_not_found"},
		{name: "directory source", source: "directory", failure: "not_regular_file"},
		{name: "oversized source", source: "large", failure: "image_too_large"},
		{name: "invalid image", source: "invalid", failure: "invalid_image"},
		{name: "unsupported image", source: "unsupported", failure: "unsupported_image"},
		{name: "canceled call", source: "canceled", failure: "tool call canceled"},
		{name: "unsafe destination", destination: "unsafe", failure: "unknown tool"},
		{name: "destination becomes unavailable", destination: "changed", failure: "image_store_unavailable"},
		{name: "plain text", plain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			work := t.TempDir()
			const relative = "media/inbound/fixture image.png"
			source := filepath.Join(work, relative)
			path := relative
			if tc.absolute {
				source = filepath.Join(t.TempDir(), "fixture image.png")
				path = source
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0700))
			require.NoError(t, os.WriteFile(source, encoded.Bytes(), 0600))
			switch tc.source {
			case "missing":
				path = "missing.png"
			case "directory":
				path = "media"
			case "large":
				require.NoError(t, os.Truncate(source, 21<<20))
			case "invalid":
				require.NoError(t, os.WriteFile(source, []byte("synthetic invalid image"), 0600))
			case "unsupported":
				require.NoError(t, os.WriteFile(source, []byte("<svg/>"), 0600))
			}
			args := fmt.Sprintf(`{"path":%q}`, path)
			if tc.source == "args" {
				args = fmt.Sprintf(`{"path":%q,"extra":true}`, path)
			}

			root := filepath.Join(t.TempDir(), "images")
			if tc.destination == "unsafe" {
				require.NoError(t, os.Mkdir(root, 0700))
				require.NoError(t, os.Chmod(root, 0755))
			}
			history := testHistory(t, fixtureConfig)
			evt := fixtureEvent(t)
			if tc.group {
				fixtureGroup(evt.Event.Message)
			}
			switch tc.reject {
			case "sender":
				evt.Event.Sender.SenderId.OpenId = new("ou_other")
			case "chat":
				evt.Event.Message.ChatId = new("oc_unlisted")
			}
			chat := value(evt.Event.Message.ChatId)
			scope := scopeFor(fixtureConfig, incoming{chat: chat, group: tc.group})
			key, err := history.writer.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			catalog, identity, err := history.writer.FeishuImageCatalog(ctx, key, scope)
			require.NoError(t, err)

			var calls int
			var replies []string
			var imported, lookup, foreign tools.TurnResult
			const reply = "Text reply"
			lookupArgs := fmt.Sprintf(`{"image_id":%q}`, id)
			b := bot{cfg: fixtureConfig, history: history, imageRoot: root, logger: zap.NewNop(),
				// A Telegram-style alias would resolve in the empty data directory.
				registry: tools.NewWithData(work, t.TempDir()),
				model: modelFunc(func(ctx context.Context, _ []conversation.Message) (string, error) {
					calls++
					turn := tools.ForTurn(ctx, nil)
					var names []string
					for _, def := range turn.Definitions() {
						names = append(names, def.Name)
						if def.Name == "import_image" {
							assert.JSONEq(t, `{"type":"object","additionalProperties":false,"required":["path"],"properties":{"path":{"type":"string","minLength":1}}}`, string(def.Parameters))
						}
					}
					if tc.destination == "unsafe" {
						assert.Equal(t, []string{"load_skill", "read_file", "write_file", "query_shell", "do_nothing", "wait_for"}, names)
					} else {
						assert.Equal(t, []string{"load_skill", "read_file", "write_file", "query_shell", "do_nothing", "get_image", "import_image", "wait_for"}, names)
					}
					if calls == 2 {
						foreign = turn.Execute(ctx, "get_image", lookupArgs)
						return reply, nil
					}
					if tc.plain {
						return reply, nil
					}
					if tc.revoked {
						allowed := history.cfg.GroupChatIDs
						history.cfg.GroupChatIDs = nil
						defer func() { history.cfg.GroupChatIDs = allowed }()
					}
					if tc.destination == "changed" {
						if err := os.WriteFile(root, []byte("synthetic obstruction"), 0600); err != nil {
							return "", err
						}
					}
					callCtx := ctx
					if tc.source == "canceled" {
						canceled, cancel := context.WithCancel(ctx)
						cancel()
						callCtx = canceled
					}
					imported = turn.Execute(callCtx, "import_image", args)
					if tc.failure == "" {
						var result struct {
							ID string `json:"image_id"`
						}
						if err := json.Unmarshal([]byte(imported.Output), &result); err != nil {
							return "", err
						}
						lookup = turn.Execute(ctx, "get_image", fmt.Sprintf(`{"image_id":%q}`, result.ID))
					}
					return reply, nil
				}),
				reply: func(_ context.Context, in incoming, post string) error {
					replies = append(replies, post)
					assert.Contains(t, []string{chat, "oc_other"}, in.chat)
					return nil
				},
			}
			q := newInbox(ctx, b.cfg, b.turn)
			defer q.close()
			receive := b.receiver(q)
			require.NoError(t, receive(ctx, evt))
			q.workers.Wait()

			switch {
			case tc.reject != "":
				assert.Zero(t, calls)
				assert.Empty(t, replies)
			case tc.failure != "":
				assert.Equal(t, 1, calls)
				assert.Equal(t, []string{richText(reply)}, replies)
				assert.JSONEq(t, fmt.Sprintf(`{"error":%q}`, tc.failure), imported.Output)
				assert.Nil(t, imported.Image)
			default:
				assert.Equal(t, 1, calls)
				assert.Equal(t, []string{richText(reply)}, replies)
			}
			if tc.reject != "" || tc.failure != "" || tc.plain {
				_, err := catalog.ImageRecord(ctx, id)
				assert.ErrorIs(t, err, vision.ErrImageNotFound)
				switch tc.destination {
				case "":
					_, err := os.Lstat(root)
					assert.ErrorIs(t, err, os.ErrNotExist)
				case "unsafe":
					entries, err := os.ReadDir(root)
					require.NoError(t, err)
					assert.Empty(t, entries)
				default:
					body, err := os.ReadFile(root)
					require.NoError(t, err)
					assert.Equal(t, "synthetic obstruction", string(body))
				}
				return
			}

			assert.JSONEq(t, lookupArgs, imported.Output)
			assert.Nil(t, imported.Image)
			assert.Nil(t, imported.Terminal)
			assert.NoError(t, imported.Err)
			require.NoError(t, lookup.Err)
			require.NotNil(t, lookup.Image)
			assert.Equal(t, id, lookup.Image.ID)
			data, ok := strings.CutPrefix(lookup.Image.Image.DataURL(), "data:image/png;base64,")
			require.True(t, ok)
			raw, err := base64.StdEncoding.DecodeString(data)
			require.NoError(t, err)
			decoded, err := png.Decode(bytes.NewReader(raw))
			require.NoError(t, err)
			assert.Equal(t, center, color.NRGBAModel.Convert(decoded.At(1, 1)))
			record, err := catalog.ImageRecord(ctx, id)
			require.NoError(t, err)
			assert.EqualValues(t, 1, record.UseCount)
			_, err = history.writer.ImageRecord(ctx, id)
			assert.ErrorIs(t, err, vision.ErrImageNotFound)

			other := fixtureEvent(t)
			other.Event.Message.ChatId = new("oc_other")
			require.NoError(t, receive(ctx, other))
			q.workers.Wait()
			assert.Equal(t, 2, calls)
			assert.Equal(t, []string{richText(reply), richText(reply)}, replies)
			assert.ErrorIs(t, foreign.Err, vision.ErrImageNotFound)
			assert.Nil(t, foreign.Image)
			entries, err := os.ReadDir(root)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, identity, entries[0].Name())
		})
	}
}
