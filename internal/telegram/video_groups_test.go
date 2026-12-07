package telegram

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
)

func TestTelegramVideoGroupWiring(t *testing.T) {
	jpegData, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, scenario := range []string{"mixed", "video album", "unnamed album", "unnamed album without extensions", "same-name album", "video", "video note", "oversized member"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				ctx, requests, provider := tickerTestModel(t, backend)
				key := tickerTestKey
				lane := openTestTopic(t, key)
				history := lane.History
				const user = 123
				payloads := map[string]string{"first": jpegData, "second": "synthetic video", "third": pngData}
				extension := ".mp4"
				if scenario == "unnamed album without extensions" {
					extension = ""
				}
				var downloaded []string
				client := &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					for name, body := range payloads {
						if strings.HasSuffix(r.URL.Path, "/"+name+extension) {
							downloaded = append(downloaded, name)
							_, _ = w.WriteString(body)
							return w.Result(), nil
						}
					}
					return nil, fmt.Errorf("unexpected mock download")
				})}
				media := newMediaTransport(t.TempDir(), client)
				media.now = func() time.Time { return time.Date(2026, 12, 7, 15, 4, 5, 0, time.Local) }
				media.images = lane.Images
				media.dataDir = lane.DataDirectory()
				media.groups = scopedMediaGroups{session: lane, userID: user}
				failures, replies := 0, 0
				b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch method {
					case "getFile":
						name := r.FormValue("file_id")
						telegramOK(w, models.File{FilePath: "fixture/" + name + extension, FileSize: int64(len(payloads[name]))})
					case "sendMessage":
						if strings.Contains(r.FormValue("text"), "telegram_media_group_unavailable") {
							failures++
						}
						telegramOK(w, models.Message{ID: 51})
					case "sendRichMessage":
						replies++
						telegramOK(w, models.Message{ID: 52})
					case "setMessageReaction", "sendChatAction":
						telegramOK(w, true)
					default:
						return nil, fmt.Errorf("unexpected mock API method %s", method)
					}
					return w.Result(), nil
				})
				queue := newTopicInbox()
				now := time.Now().Add(-time.Second)
				makeMessage := func(id int, file, caption string) *models.Message {
					msg := update(int64(id), id, key.ThreadID, key.ChatID, user, "").Message
					msg.Caption = caption
					msg.Video = &models.Video{FileID: file}
					return msg
				}
				target := makeMessage(22, "second", "video caption")
				msgs := []*models.Message{target}
				switch scenario {
				case "mixed", "oversized member":
					first, third := makeMessage(21, "first", "first caption"), makeMessage(23, "third", "third caption")
					first.Video, third.Video = nil, nil
					first.Photo = []models.PhotoSize{{FileID: "first", Width: 8, Height: 8}}
					third.Photo = []models.PhotoSize{{FileID: "third", Width: 8, Height: 8}}
					msgs = []*models.Message{third, target, first}
					if scenario == "oversized member" {
						target.Video.FileSize = maxDownloadBytes + 1
					}
				case "video album", "unnamed album", "unnamed album without extensions", "same-name album":
					first := makeMessage(21, "first", "first caption")
					if scenario == "video album" || scenario == "same-name album" {
						first.Video.FileName = "first.mp4"
						target.Video.FileName = "second.mp4"
					}
					if scenario == "same-name album" {
						target.Video.FileName = first.Video.FileName
					}
					msgs = append(msgs, first)
				case "video":
					target.ForwardOrigin = &models.MessageOrigin{}
				case "video note":
					target.Video = nil
					target.VideoNote = &models.VideoNote{FileID: "second"}
				}
				for _, msg := range msgs {
					if len(msgs) > 1 {
						msg.MediaGroupID = "video-group"
					}
					_, item, ok := route(msg, key.ChatID, user, 100, "", nil)
					if !ok || queue.admit(item, now) != inboxAccepted {
						t.Fatal("media input was not admitted")
					}
				}
				session := conversation.New(provider, history, key)
				done := make(chan struct{}, 1)
				serve := func(item incoming) {
					go func() {
						serveTurn(ctx, b, key, session, queue, item, zap.NewNop(), media, nil)
						done <- struct{}{}
					}()
				}
				next := func() tickerTestRequest {
					t.Helper()
					select {
					case req := <-requests:
						return req
					case <-done:
						t.Fatal("turn ended before inference")
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					return tickerTestRequest{}
				}
				serve(queue.pop())
				if scenario == "oversized member" || scenario == "same-name album" {
					select {
					case req := <-requests:
						req.reply <- tickerTestResponse{fail: true}
						t.Fatal("partial group reached inference")
					case <-done:
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
					group, err := media.groups.LoadTelegramMediaGroup(ctx, key, user, "video-group", 0)
					wantDownloads := []string{"first"}
					if scenario == "same-name album" {
						wantDownloads = append(wantDownloads, "second")
					}
					if err != nil || group.ID != "" || failures != 1 || !slices.Equal(downloaded, wantDownloads) {
						t.Fatalf("group did not fail atomically: %v %v", downloaded, err)
					}
					if scenario == "same-name album" {
						dir := filepath.Join(lane.DataDirectory(), "media", "inbound", "261207_150405")
						entries, err := os.ReadDir(dir)
						require.NoError(t, err)
						require.Empty(t, entries)
						target.MediaGroupID = ""
						_, retry, ok := route(target, key.ChatID, user, 100, "", nil)
						require.True(t, ok)
						retried, err := standaloneVideo(retry).stage(ctx, b, media, key)
						require.NoError(t, err)
						require.Len(t, retried.Members, 1)
						body, err := os.ReadFile(retried.Members[0].Reference)
						require.NoError(t, err)
						require.Equal(t, payloads["second"], string(body))
					}
					return
				}
				check := func(req tickerTestRequest, question string) {
					t.Helper()
					header, data, ok := strings.Cut(req.items[0].text, "\n")
					var body struct {
						Members []struct {
							Number    int    `json:"member"`
							Kind      string `json:"type"`
							Image     string `json:"image"`
							ImagePart int    `json:"native_image_part"`
							Path      string
							Caption   string
						}
						Question string
					}
					if !ok || json.Unmarshal([]byte(data), &body) != nil || len(body.Members) != len(msgs) || body.Question != question {
						t.Fatalf("wrong ordered metadata: %q", req.items[0].text)
					}
					if !strings.Contains(header, "Numbered members are in Telegram order") ||
						(question != "" && !strings.Contains(header, "reference data only")) {
						t.Fatal("missing order or caption provenance")
					}
					var parts int
					for i, member := range body.Members {
						if member.Number != i+1 || member.Caption == "" || scenario == "mixed" && member.Kind != []string{"photo", "video", "photo"}[i] {
							t.Fatalf("member numbering/caption missing: %+v", member)
						}
						if member.Kind == "photo" {
							parts++
							if member.ImagePart != parts || member.Path != "" || len(req.imageLabels) != 1 || !strings.Contains(req.imageLabels[0], member.Image) {
								t.Fatalf("wrong image mapping: %+v", member)
							}
						} else if !strings.HasPrefix(member.Path, filepath.Join(lane.DataDirectory(), "media", "inbound")+string(filepath.Separator)) || member.Image != "" ||
							(scenario == "video note") != (member.Kind == "video_note") {
							t.Fatalf("wrong video mapping: %+v", member)
						}
					}
					if scenario == "video album" {
						require.Equal(t, filepath.Dir(body.Members[0].Path), filepath.Dir(body.Members[1].Path))
						require.Equal(t, "first.mp4", filepath.Base(body.Members[0].Path))
						require.Equal(t, "second.mp4", filepath.Base(body.Members[1].Path))
					}
					if strings.HasPrefix(scenario, "unnamed album") {
						wantExtension := extension
						if wantExtension == "" {
							wantExtension = ".bin"
						}
						first, second := body.Members[0].Path, body.Members[1].Path
						require.Equal(t, filepath.Dir(first), filepath.Dir(second))
						require.NotEqual(t, first, second)
						for i, file := range []string{first, second} {
							require.Equal(t, wantExtension, filepath.Ext(file))
							content, err := os.ReadFile(file)
							require.NoError(t, err)
							require.Equal(t, payloads[[]string{"first", "second"}[i]], string(content))
						}
					}
					if scenario == "mixed" && !slices.Equal(req.imageURLs, []string{
						"data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte(jpegData)),
						"data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(pngData)),
					}) {
						t.Fatal("photo payloads do not match original member order")
					}
					if parts != len(req.imageURLs) || len(req.items) != 1+parts {
						t.Fatal("wrong number of native parts or messages")
					}
				}
				req := next()
				check(req, "")
				initial := req.items[0].text
				req.reply <- tickerTestResponse{text: "Fixture answer"}
				waitTicker(t, ctx, done)
				_, rows := loadContextTestTurns(t, history, key)
				if replies != 1 || len(rows) != 1 || rows[0].User != initial {
					t.Fatal("original metadata was not stored intact")
				}
				if !serveContextCommand(ctx, b, key, session, commandNew, zap.NewNop()) {
					t.Fatal("could not reset topic")
				}
				reply := update(40, 40, key.ThreadID, key.ChatID, user, "Old video question").Message
				reply.ReplyToMessage = target
				_, item, ok := route(reply, key.ChatID, user, 100, "", nil)
				if !ok || item.groupReply == nil {
					t.Fatal("old video reply did not route")
				}
				serve(item)
				req = next()
				check(req, "Old video question")
				req.reply <- tickerTestResponse{text: "Restored answer"}
				waitTicker(t, ctx, done)
				if len(downloaded) != len(msgs) || failures != 0 {
					t.Fatal("restoration downloaded an old member or failed")
				}
				group, err := media.groups.LoadTelegramMediaGroup(ctx, key, user, target.MediaGroupID, target.ID)
				if err != nil || group.ID == "" {
					t.Fatalf("missing saved video group: %v", err)
				}
				for _, member := range group.Members {
					if member.MessageID == target.ID {
						require.NoError(t, os.Remove(member.Reference))
					}
				}
				before := replies
				// Rebuild the inbox to bypass its in-memory deduplication.
				queue = newTopicInbox()
				for _, msg := range msgs {
					_, original, ok := route(msg, key.ChatID, user, 100, "", nil)
					require.True(t, ok)
					require.Equal(t, inboxAccepted, queue.admit(original, now))
				}
				serve(queue.pop())
				select {
				case req := <-requests:
					req.reply <- tickerTestResponse{fail: true}
					t.Fatal("redelivery reached inference after a registered video was deleted")
				case <-done:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				require.Zero(t, failures)
				require.Equal(t, before, replies)
				require.Len(t, downloaded, len(msgs))

				serve(item)
				select {
				case req := <-requests:
					req.reply <- tickerTestResponse{fail: true}
					t.Fatal("missing video reached inference")
				case <-done:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if failures != 1 || len(downloaded) != len(msgs) || replies != before {
					t.Fatal("missing video did not produce exactly one resend without another download or reply")
				}

			})
		}
	}
}

func TestStandaloneTelegramVideoOriginGate(t *testing.T) {
	key := tickerTestKey
	const user = 123
	for _, note := range []bool{false, true} {
		msg := update(1, 20, key.ThreadID, key.ChatID, user, "").Message
		if note {
			msg.VideoNote = &models.VideoNote{FileID: "fixture"}
		} else {
			msg.Video = &models.Video{FileID: "fixture"}
		}
		msg.ForwardOrigin = &models.MessageOrigin{}
		_, item, ok := route(msg, key.ChatID, user, 100, "", nil)
		if !ok || item.attachment == nil || item.albumMemberDenied {
			t.Fatal("authorized human forward was denied")
		}
		msg.IsAutomaticForward = true
		_, item, ok = route(msg, key.ChatID, user, 100, "", nil)
		if !ok || !item.albumMemberDenied {
			t.Fatal("automatic forward was eligible for staging")
		}
	}
}
