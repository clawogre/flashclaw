package feishu

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

func TestFeishuRichPostReceiver(t *testing.T) {
	// A synthetic post using textual numbering, not a captured client event.
	const paragraphs = `[ {"tag":"text","text":"请比较："} ],` +
		`[ {"tag":"text","text":"1. 方案甲"} ],` +
		`[ {"tag":"text","text":"2. "},{"tag":"a","text":"方案乙","href":"https://example.invalid"} ],` +
		`[ {"tag":"text","text":"你推荐哪一个？"} ]`
	const want = "请比较：\n1. 方案甲\n2. 方案乙\n你推荐哪一个？"
	const unsupported = `{"tag":"unknown","file_key":"file_v3_fixture"}`
	for _, tc := range []struct {
		name, paragraphs, wantInput, wantNotice          string
		group, mention, noMention, deny, unlisted, plain bool
	}{
		{name: "private", paragraphs: paragraphs, wantInput: want},
		{name: "authorized group with structured mention", paragraphs: paragraphs, group: true, mention: true, wantInput: want},
		{name: "authorized group without mention enabled", paragraphs: paragraphs, group: true, noMention: true, wantInput: want},
		{name: "required mention missing", paragraphs: paragraphs, group: true},
		{name: "text looking like a mention does not qualify", paragraphs: `[{"tag":"text","text":"@_user_1 hello"}]`, group: true},
		{name: "unlisted group", paragraphs: paragraphs, group: true, mention: true, unlisted: true},
		{name: "unauthorized sender", paragraphs: paragraphs, group: true, mention: true, deny: true},
		{name: "plain numbered text unchanged", plain: true, wantInput: "1. 方案甲\n2. 方案乙"},
		{name: "unsupported media batch gets notice", paragraphs: `[` + unsupported + `,` + unsupported + `]`, wantNotice: unsupportedPostNotice},
		{name: "unsupported media batch with text", paragraphs: paragraphs + `,[` + unsupported + `,` + unsupported + `]`, wantInput: want + "\n\n" + unsupportedPostPart},
		{name: "mention-only post is not a turn", group: true, mention: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig
			evt := fixtureEvent(t)
			m := evt.Event.Message
			if tc.group {
				fixtureGroup(m)
			}
			if tc.noMention {
				cfg.GroupNoMentionChatIDs = []string{value(m.ChatId)}
			}
			if tc.unlisted {
				m.ChatId = new("oc_unlisted")
			}
			if tc.deny {
				evt.Event.Sender.SenderId.OpenId = new("ou_other")
			}
			content := tc.paragraphs
			if tc.mention {
				if content != "" {
					content = "," + content
				}
				content = "[" + postAt + "]" + content
			}
			if tc.plain {
				m.Content = new(`{"text":"1. 方案甲\n2. 方案乙"}`)
			} else {
				m.MessageType, m.Content = new("post"), new(`{"content":[`+content+`]}`)
			}
			var inputs, replies []string
			b := bot{cfg: cfg, storage: testChannels(t), logger: zap.NewNop(),
				model: modelFunc(func(_ context.Context, messages []conversation.Message) (string, error) {
					for _, msg := range messages {
						if msg.Role == "user" {
							inputs = append(inputs, msg.Content)
						}
					}
					return "已收到", nil
				}),
				reply: func(_ context.Context, in incoming, content string) error {
					assert.Equal(t, value(m.ChatId), in.chat)
					replies = append(replies, content)
					return nil
				},
			}
			q := newInbox(t.Context(), cfg, b.turn)
			defer q.close()
			require.NoError(t, b.receiver(q)(t.Context(), evt))
			require.NoError(t, b.receiver(q)(t.Context(), evt))
			q.workers.Wait()
			if tc.wantInput != "" {
				assert.Equal(t, []string{tc.wantInput}, inputs)
				assert.Equal(t, []string{richText("已收到")}, replies)
			} else {
				assert.Empty(t, inputs)
				if tc.wantNotice != "" {
					assert.Equal(t, []string{richText(tc.wantNotice)}, replies)
				} else {
					assert.Empty(t, replies)
				}
			}
		})
	}
}

func TestFeishuPureMediaPostBundle(t *testing.T) {
	const nodeA = `{"tag":"media","file_key":"file_fixture_a","file_name":"one.mp4"}`
	const nodeB = `{"tag":"media","file_key":"file_fixture_b","file_name":"one.mp4"}`
	for _, tc := range []struct {
		name                     string
		withImage, fail, unnamed bool
	}{
		{name: "two unnamed files and no text", unnamed: true},
		{name: "two same-name files and a picture without text", withImage: true},
		{name: "second same-name file fails without publishing a partial turn", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store, channels, _ := openTestStore(t, dir)
			var pixels bytes.Buffer
			require.NoError(t, png.Encode(&pixels, image.NewNRGBA(image.Rect(0, 0, 3, 3))))
			var requests, replies, input []string
			var imageIDs []string
			httpClient := newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, syntheticImageToken)
					return w.Result(), nil
				}
				key, ok := strings.CutPrefix(r.URL.Path, "/open-apis/im/v1/messages/om_first/resources/")
				assert.True(t, ok)
				requests = append(requests, key)
				switch key {
				case "img_v3_fixture":
					assert.Equal(t, "image", r.URL.Query().Get("type"))
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(pixels.Bytes())
				case "file_fixture_a", "file_fixture_b":
					assert.Equal(t, "file", r.URL.Query().Get("type"))
					if key == "file_fixture_b" && tc.fail {
						w.WriteHeader(http.StatusForbidden)
					} else {
						w.Header().Set("Content-Type", "application/octet-stream")
						_, _ = io.WriteString(w, key+" fixture bytes")
					}
				default:
					t.Errorf("unexpected fixture resource %q", key)
					w.WriteHeader(http.StatusNotFound)
				}
				return w.Result(), nil
			}))
			files := newFileIngress(fixtureConfig, "https://feishu.example.invalid", httpClient)
			b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(), files: files,
				images: &imageIngress{api: files.api, slots: make(chan struct{}, 1)},
				model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
					current := messages[len(messages)-1]
					input = append(input, current.Content)
					imageIDs = append(imageIDs, current.ImageIDs...)
					_, parts, err := conversation.TakeModelImages(ctx, messages)
					if tc.withImage {
						assert.Len(t, parts[len(messages)-1], 1)
					}
					return "fixture reply", err
				}),
				reply: func(_ context.Context, _ incoming, content string) error {
					replies = append(replies, content)
					return nil
				},
			}
			nodes := nodeA + "," + nodeB
			if tc.unnamed {
				nodes = strings.ReplaceAll(nodes, `,"file_name":"one.mp4"`, "")
			}
			if tc.withImage {
				nodes = nodeA + "," + postImg + "," + nodeB
			}
			evt := fixtureEvent(t)
			evt.Event.Message.MessageType = new("post")
			evt.Event.Message.Content = new(`{"content":[[` + nodes + `]]}`)
			in, ok := accept(b.cfg, evt)
			require.True(t, ok)
			for range 2 {
				q := newInbox(ctx, b.cfg, b.turn)
				t.Cleanup(q.close)
				require.NoError(t, b.receiver(q)(ctx, evt))
				q.workers.Wait()
				if tc.fail {
					break
				}
			}
			scope := scopeFor(b.cfg, in)
			native, err := store.Lookup(ctx, feishuIdentity(scope), b.authorizeIdentity)
			require.NoError(t, err)
			parts, err := store.MediaByMessage(ctx, native, in.id)
			require.NoError(t, err)
			if tc.fail {
				assert.Equal(t, []string{"file_fixture_a", "file_fixture_b"}, requests)
				assert.Empty(t, input)
				assert.Empty(t, parts)
				assert.Equal(t, []string{richText(fileFailureNotice)}, replies)
				files, err := filepath.Glob(filepath.Join(dir, "media", "inbound", "*", "*"))
				require.NoError(t, err)
				assert.Empty(t, files)
				return
			}
			wantRequests := []string{"file_fixture_a", "file_fixture_b"}
			wantKinds := []string{"document", "document"}
			if tc.withImage {
				wantRequests = append(wantRequests, "img_v3_fixture")
				wantKinds = []string{"document", "image", "document"}
			}
			assert.Equal(t, wantRequests, requests)
			assert.Equal(t, []string{richText("fixture reply")}, replies)
			require.Len(t, input, 1)
			require.Len(t, parts, len(wantKinds))
			for i, part := range parts {
				assert.Equal(t, wantKinds[i], part.Kind)
				assert.Equal(t, i, part.Part)
			}
			if tc.withImage {
				require.Len(t, imageIDs, 1)
				require.NotNil(t, parts[1].ImageID)
				assert.Equal(t, imageIDs[0], *parts[1].ImageID)
			}
			last := len(parts) - 1
			require.NotNil(t, parts[0].FileRef)
			require.NotNil(t, parts[last].FileRef)
			assert.NotEqual(t, *parts[0].FileRef, *parts[last].FileRef)
			assert.NotEqual(t, filepath.Base(*parts[0].FileRef), filepath.Base(*parts[last].FileRef))
			name := "one.mp4"
			if tc.unnamed {
				name = "feishu-media.bin"
			}
			assert.Equal(t, 2, strings.Count(input[0], "文件名："+strconv.Quote(name)))
			for _, index := range []int{0, last} {
				require.NotNil(t, parts[index].FileRef)
				file := filepath.Join(dir, filepath.FromSlash(*parts[index].FileRef))
				ext := filepath.Ext(name)
				assert.True(t, strings.HasPrefix(filepath.Base(file), strings.TrimSuffix(name, ext)+"-"))
				assert.Equal(t, ext, filepath.Ext(file))
				assert.Contains(t, input[0], file)
				data, err := os.ReadFile(file)
				require.NoError(t, err)
				key := wantRequests[0]
				if index > 0 {
					key = wantRequests[1]
				}
				assert.Equal(t, key+" fixture bytes", string(data))
			}
		})
	}
}
