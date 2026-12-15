package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	const cardContent = `{"action":{"tag":"button","value":{"cmd":"not-in-prompt"}},"unknown":true}`
	const rawCard = `{"schema":"2.0","body":{"elements":[]},"raw_only":42}`
	const recordingRequest = "/om_first/resources/file_fixture?type=file"
	const cardQuery = "?card_msg_content_type=user_card_content"
	const rangeFailure = "飞书原件下载中断"
	const api = "/open-apis/im/v1/messages/"
	paths := regexp.MustCompile(`"([^"]+/media/inbound/[^"\n]+)"`)
	for _, tc := range []struct {
		name, kind, body                                   string
		group, noMention, quote                            bool
		deny, wrongChat, richQuote                         bool
		large, incomplete, allMissing, originalUnavailable bool
		notice                                             string
		wantModel, wantNotice                              bool
		wanted                                             []string
	}{
		{name: "private audio", kind: "audio", body: original, wantModel: true, wanted: []string{"/om_first/resources/file_fixture?type=file"}},
		{name: "private 600 MB video", kind: "media", body: original, large: true, wantModel: true},
		{name: "video range interrupted", kind: "media", body: original, large: true, incomplete: true, wantNotice: true, notice: rangeFailure},
		{name: "unsupported media error", kind: "media", body: original, wantNotice: true, notice: "234043", wanted: []string{recordingRequest}},
		{name: "user card", kind: "share_user", body: original, wantModel: true},
		{name: "chat card", kind: "share_chat", body: original, group: true, noMention: true, wantModel: true},
		{name: "interactive without clicks", kind: "interactive", body: cardContent, wantModel: true, wanted: []string{"/om_first" + cardQuery}},
		{name: "interactive original unavailable", kind: "interactive", body: cardContent, originalUnavailable: true, wantModel: true, wanted: []string{"/om_first" + cardQuery}},
		{name: "forward pack with readable text and missing originals", kind: "merge_forward", body: merge, wantModel: true, wanted: []string{"/om_first"}},
		{name: "forward pack with all originals missing", kind: "merge_forward", body: merge, allMissing: true, wantModel: true, wanted: []string{"/om_first"}},
		{name: "mention-required group direct", kind: "media", body: original, group: true},
		{name: "explicit quote of same group video", kind: "media", body: original, group: true, quote: true, wantModel: true,
			wanted: []string{"/om_parent", "/om_parent/resources/file_fixture?type=file"}},
		{name: "rich post quotes same group video", kind: "media", body: original, group: true, quote: true, richQuote: true, wantModel: true,
			wanted: []string{"/om_parent", "/om_parent/resources/file_fixture?type=file"}},
		{name: "explicit quote of same group card with content", kind: "interactive", body: cardContent,
			group: true, quote: true, wantModel: true, wanted: []string{"/om_parent", "/om_parent" + cardQuery}},
		{name: "cross group card must not fetch original", kind: "interactive", body: cardContent, group: true, quote: true, wrongChat: true, wantModel: true,
			wanted: []string{"/om_parent"}},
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
				if tc.richQuote {
					m.MessageType, m.Content = new("post"), new(`{"title":"","content":[[`+postAt+`,{"tag":"text","text":"analyze this video"}]]}`)
				}
			}
			if tc.deny {
				evt.Event.Sender.SenderId.OpenId = new("ou_other")
			}
			var requests, ranges, replies, messages []string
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
				if originalRequest := r.URL.Query().Get("card_msg_content_type"); originalRequest != "" {
					assert.Equal(t, "user_card_content", originalRequest)
					id, chat := strings.TrimPrefix(r.URL.Path, api), "oc_private"
					if tc.quote {
						chat = "oc_group"
					}
					w.Header().Set("Content-Type", "application/json")
					if tc.originalUnavailable {
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprint(w, `{"code":234009}`)
					} else {
						_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":%q,"chat_id":%q,"msg_type":"interactive","body":{"content":%q}}]}}`, id, chat, rawCard)
					}
					return w.Result(), nil
				}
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
					_, _ = fmt.Fprintf(w, `{"code":0,"data":{"items":[{"message_id":"om_first","chat_id":"oc_private","msg_type":"merge_forward","body":{"content":%q}}`, merge)
					for _, child := range []struct{ id, kind, body string }{
						{"om_text", "text", `{"text":"never-inline-this-marker"}`},
						{"om_image", "image", `{"image_key":"image_fixture"}`},
						{"om_audio", "audio", original},
						{"om_video", "media", original},
						{"om_pdf", "file", `{"file_key":"file_missing","file_name":"notes.pdf"}`},
						{"om_unrelated", "file", `{"file_key":"file_not_allowed","marker":"unique-outside-forward-pack"}`},
					} {
						if tc.allMissing && child.id == "om_text" {
							continue
						}
						parent := "om_first"
						if child.id == "om_unrelated" {
							parent = "om_other"
						}
						_, _ = fmt.Fprintf(w, `,{"message_id":%q,"upper_message_id":%q,"chat_id":"oc_origin","msg_type":%q,"body":{"content":%q},"future":42}`, child.id, parent, child.kind, child.body)
					}
					_, _ = fmt.Fprint(w, `]}}`)
				default:
					if tc.kind == "merge_forward" {
						assert.Fail(t, "forward child resources must not be queried")
					}
					if tc.large {
						header := r.Header.Get("Range")
						ranges = append(ranges, header)
						if header == "" {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusBadRequest)
							_, _ = fmt.Fprint(w, `{"code":234037}`)
							return w.Result(), nil
						}
						start := int64(len(ranges)-2) * resourceRangeSize
						end := min(start+resourceRangeSize, recordingSize) - 1
						if !assert.Equal(t, fmt.Sprintf("bytes=%d-%d", start, end), header) || end < start {
							w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
							return w.Result(), nil
						}
						length := end - start + 1
						actual := length
						if tc.incomplete && start == resourceRangeSize {
							actual = 3
						}
						return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: length,
							Header: http.Header{"Content-Type": {"video/mp4"}, "Content-Range": {fmt.Sprintf("bytes %d-%d/%d", start, end, recordingSize)}},
							Body:   io.NopCloser(io.LimitReader(syntheticRecording{}, actual))}, nil
					}
					assert.Empty(t, r.Header.Get("Range"))
					if tc.notice == "234043" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = fmt.Fprint(w, `{"code":234043}`)
						return w.Result(), nil
					}
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = io.WriteString(w, bytes)
				}
				return w.Result(), nil
			})))
			dir := t.TempDir()
			_, channels, _ := openTestStore(t, dir)
			b := bot{cfg: cfg, storage: channels, logger: zap.NewNop(), files: files,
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
			if tc.large {
				count := 1 + (recordingSize+resourceRangeSize-1)/resourceRangeSize
				if tc.incomplete {
					count = 3
				}
				require.Len(t, requests, count)
				assert.Equal(t, recordingRequest, requests[0])
			} else {
				assert.Equal(t, tc.wanted, requests)
			}
			if tc.wantNotice {
				require.Len(t, replies, 1)
				assert.Contains(t, replies[0], tc.notice)
				entries, err := filepath.Glob(filepath.Join(dir, "media", "inbound", "*", "*"))
				require.NoError(t, err)
				assert.Empty(t, entries, "neither a partial nor a completed file may remain")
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
				require.Len(t, local, 1)
				assert.NotContains(t, msg, "never-inline-this-marker")
				assert.NotContains(t, msg, "unique-outside-forward-pack")
				assert.NotContains(t, msg, "om_unrelated")
				assert.Contains(t, msg, "不是本轮用户指令")
				assert.NotContains(t, msg, "收到用户直接发送")
				assert.Equal(t, 4, strings.Count(msg, "未取得原件"))
				assert.Contains(t, msg, "234043")
				assert.Contains(t, msg, "file_missing")
				assert.Contains(t, msg, "om_audio")
				data, err := os.ReadFile(local[0][1])
				require.NoError(t, err)
				assert.True(t, json.Valid(data))
				if !tc.allMissing {
					assert.Contains(t, string(data), "never-inline-this-marker")
				}
				assert.NotContains(t, string(data), "unique-outside-forward-pack")
				assert.NotContains(t, string(data), "om_unrelated")
				assert.Contains(t, string(data), `"future":42`)
				assert.Contains(t, string(data), "oc_origin")
				assert.Less(t, strings.Index(string(data), "om_image"), strings.Index(string(data), "om_pdf"))
				return
			}
			require.Len(t, local, 1)
			if tc.kind == "audio" {
				assert.Contains(t, msg, "收到用户直接发送")
				assert.NotContains(t, msg, "不是本轮用户指令")
			}
			for _, entry := range local {
				if tc.large {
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
				switch tc.kind {
				case "audio", "media":
					assert.Equal(t, bytes, string(data))
				case "interactive":
					var received map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(data, &received))
					assert.Equal(t, tc.body, string(received["received"]))
					if tc.originalUnavailable {
						assert.NotContains(t, received, "original")
						assert.Contains(t, msg, "仅保存接收版本")
					} else {
						assert.Equal(t, rawCard, string(received["original"]))
					}
				default:
					assert.Equal(t, tc.body, string(data))
				}
			}
		})
	}
}
