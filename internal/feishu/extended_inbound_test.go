package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

type syntheticRecording struct{}

func (syntheticRecording) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestExtendedFeishuInbound(t *testing.T) {
	const original = `{"file_key":"file_fixture","file_name":"original.mp4","future":{"key":"not-in-prompt"}}`
	const merge = `{"title":"fixture-forward","future":{"key":"preserve-me"}}`
	const bytes = "fixture-unmodified-file"
	const recordingSize = 600_000_000
	const api = "/open-apis/im/v1/messages/"
	paths := regexp.MustCompile(`"([^"]+/media/inbound/[^"\n]+)"`)
	for _, tc := range []struct {
		name, kind, body            string
		group, noMention, quote     bool
		deny, wrongChat, incomplete bool
		wantModel, wantNotice       bool
		wanted                      []string
	}{
		{name: "private audio", kind: "audio", body: original, wantModel: true, wanted: []string{"/om_first/resources/file_fixture?type=file"}},
		{name: "private video", kind: "media", body: original, wantModel: true, wanted: []string{"/om_first/resources/file_fixture?type=file"}},
		{name: "video response interrupted", kind: "media", body: original, incomplete: true, wantNotice: true, wanted: []string{"/om_first/resources/file_fixture?type=file"}},
		{name: "user card", kind: "share_user", body: original, wantModel: true},
		{name: "chat card", kind: "share_chat", body: original, group: true, noMention: true, wantModel: true},
		{name: "interactive without clicks", kind: "interactive", body: `{"action":{"tag":"button","value":{"cmd":"not-in-prompt"}},"unknown":true}`, wantModel: true},
		{name: "forward pack with a missing file", kind: "merge_forward", body: merge, wantModel: true,
			wanted: []string{"/om_first", "/om_image/resources/image_fixture?type=image", "/om_audio/resources/file_fixture?type=file", "/om_video/resources/file_fixture?type=file", "/om_pdf/resources/file_missing?type=file"}},
		{name: "mention-required group direct", kind: "media", body: original, group: true},
		{name: "explicit quote of same group video", kind: "media", body: original, group: true, quote: true, wantModel: true,
			wanted: []string{"/om_parent", "/om_parent/resources/file_fixture?type=file"}},
		{name: "explicit quote of same group card with content", kind: "interactive", body: `{"action":{"tag":"button","value":{"cmd":"not-in-prompt"}},"unknown":true}`,
			group: true, quote: true, wantModel: true, wanted: []string{"/om_parent"}},
		{name: "mismatched quoted group", kind: "media", body: original, group: true, quote: true, wrongChat: true, wantModel: true,
			wanted: []string{"/om_parent"}},
		{name: "another sender", kind: "media", body: original, deny: true},
		{name: "sticker", kind: "sticker", body: original},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fixtureConfig
			if tc.noMention {
				cfg.GroupNoMentionChatIDs = []string{"oc_group"}
			}
			evt := fixtureEvent(t)
			m := evt.Event.Message
			m.MessageType, m.Content = new(tc.kind), new(tc.body)
			if tc.group {
				fixtureGroup(m)
				m.Content, m.Mentions = new(tc.body), nil
			}
			if tc.quote {
				fixtureGroup(m)
				m.MessageType, m.Content, m.ParentId = new("text"), new(`{"text":"@_user_1 analyze this video"}`), new("om_parent")
			}
			if tc.deny {
				evt.Event.Sender.SenderId.OpenId = new("ou_other")
			}
			var requests, replies, messages []string
			files := newFileIngress(cfg, "https://feishu.example.invalid", newImageBoundHTTPClient(imageTestTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, syntheticImageToken)
					return w.Result(), nil
				}
				assert.True(t, strings.HasPrefix(r.URL.Path, api))
				assert.Equal(t, "feishu.example.invalid", r.URL.Host)
				assert.Equal(t, http.MethodGet, r.Method)
				requests = append(requests, strings.TrimPrefix(r.URL.RequestURI(), strings.TrimSuffix(api, "/")))
				switch r.URL.Path {
				case api + "om_parent":
					chat := "oc_group"
					if tc.wrongChat {
						chat = "oc_other"
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":"om_parent","chat_id":%q,"msg_type":%q,"body":{"content":%q}}]}}`, chat, tc.kind, tc.body)
				case api + "om_first":
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":"om_first","chat_id":"oc_private","msg_type":"merge_forward","body":{"content":%q}},`, merge)
					for i, child := range []struct{ id, kind, body string }{
						{"om_text", "text", `{"text":"never-inline-this-marker"}`},
						{"om_image", "image", `{"image_key":"image_fixture"}`},
						{"om_audio", "audio", original},
						{"om_video", "media", original},
						{"om_pdf", "file", `{"file_key":"file_missing","file_name":"notes.pdf"}`},
						{"om_unrelated", "file", `{"file_key":"file_not_allowed"}`},
					} {
						if i != 0 {
							_, _ = fmt.Fprint(w, ",")
						}
						parent := "om_first"
						if child.id == "om_unrelated" {
							parent = "om_other"
						}
						_, _ = fmt.Fprintf(w, `{"message_id":%q,"upper_message_id":%q,"chat_id":"oc_origin","msg_type":%q,"body":{"content":%q},"future":42}`, child.id, parent, child.kind, child.body)
					}
					_, _ = fmt.Fprint(w, `]}}`)
				default:
					if !tc.incomplete && ((tc.name == "private video" && r.URL.Path == api+"om_first/resources/file_fixture") || r.URL.Path == api+"om_video/resources/file_fixture") {
						return &http.Response{StatusCode: http.StatusOK, ContentLength: recordingSize,
							Header: http.Header{"Content-Type": {"video/mp4"}}, Body: io.NopCloser(io.LimitReader(syntheticRecording{}, recordingSize))}, nil
					}
					if strings.HasSuffix(r.URL.Path, "/file_missing") {
						w.WriteHeader(http.StatusForbidden)
						return w.Result(), nil
					}
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = io.WriteString(w, bytes)
				}
				resp := w.Result()
				if tc.incomplete && strings.Contains(r.URL.Path, "/resources/") {
					resp.ContentLength = 600_000_000
				}
				return resp, nil
			})))
			b := bot{cfg: cfg, storage: testChannels(t), logger: zap.NewNop(), files: files,
				reply: func(_ context.Context, _ incoming, content string) error {
					replies = append(replies, content)
					return nil
				},
				model: modelFunc(func(_ context.Context, messagesIn []conversation.Message) (string, error) {
					messages = append(messages, messagesIn[len(messagesIn)-1].Content)
					return "fixture answer", nil
				})}
			ctx := t.Context()
			q := newInbox(ctx, cfg, b.turn)
			defer q.close()
			receive := b.receiver(q)
			require.NoError(t, receive(ctx, evt))
			q.workers.Wait()
			require.NoError(t, receive(ctx, evt))
			q.workers.Wait()
			assert.Equal(t, tc.wanted, requests)
			if tc.wantNotice {
				require.Len(t, replies, 1)
				assert.Contains(t, replies[0], "未能完整接收")
			}
			if !tc.wantModel {
				assert.Empty(t, messages)
				if !tc.wantNotice {
					assert.Empty(t, replies)
				}
				return
			}
			require.Len(t, messages, 1)
			msg := messages[0]
			assert.NotContains(t, msg, "not-in-prompt")
			if tc.quote {
				assert.Contains(t, msg, "analyze this video")
			}
			if tc.wrongChat {
				assert.Empty(t, paths.FindAllStringSubmatch(msg, -1))
				return
			}
			local := paths.FindAllStringSubmatch(msg, -1)
			if tc.kind == "merge_forward" {
				require.Len(t, local, 4)
				assert.NotContains(t, msg, "never-inline-this-marker")
				assert.Contains(t, msg, "下载失败，未收到")
				assert.Contains(t, msg, "file_missing")
				data, err := os.ReadFile(local[0][1])
				require.NoError(t, err)
				assert.True(t, json.Valid(data))
				assert.Contains(t, string(data), "never-inline-this-marker")
				assert.Contains(t, string(data), `"future":42`)
				assert.Less(t, strings.Index(string(data), "om_image"), strings.Index(string(data), "om_pdf"))
				local = local[1:]
			} else {
				require.Len(t, local, 1)
			}
			for i, entry := range local {
				if tc.name == "private video" || (tc.kind == "merge_forward" && i == 2) {
					f, err := os.Open(entry[1])
					require.NoError(t, err)
					defer f.Close()
					info, err := f.Stat()
					require.NoError(t, err)
					require.EqualValues(t, recordingSize, info.Size())
					for _, offset := range []int64{0, recordingSize / 2, recordingSize - 4} {
						buf := []byte{1, 1, 1, 1}
						_, err := f.ReadAt(buf, offset)
						require.NoError(t, err)
						assert.Equal(t, []byte{0, 0, 0, 0}, buf)
					}
					continue
				}
				data, err := os.ReadFile(entry[1])
				require.NoError(t, err)
				if tc.kind == "audio" || tc.kind == "media" || tc.kind == "merge_forward" {
					assert.Equal(t, bytes, string(data))
				} else {
					assert.Equal(t, tc.body, string(data))
				}
			}
		})
	}
}
