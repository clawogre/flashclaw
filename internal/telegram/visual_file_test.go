package telegram

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestExplicitVisualFileTransport(t *testing.T) {
	_, fixture := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, source := range []string{"local", "document caption", "document reply", "document only", "local missing", "document malformed", "document unavailable"} {
			t.Run(backend+"/"+source, func(t *testing.T) {
				if source == "local" && runtime.GOOS != "linux" {
					t.Skip("local visual file reads require Linux")
				}
				const user = 710
				const caption = "What color is this?"
				const localPath = "fixture image.png"
				ctx, requests, provider := tickerTestModel(t, backend)
				key := tickerTestKey
				history := openContextTestStore(t)
				media := newMediaTransport(t.TempDir(), nil)
				media.images = vision.NewStore(media.workspace, history)
				doc := &models.Document{FileID: "test-document", FileName: "test.png"}
				msg := update(1, 17, key.ThreadID, key.ChatID, user, "").Message
				isLocal := strings.HasPrefix(source, "local")
				question := caption
				var reason string
				switch source {
				case "local", "local missing":
					msg.Text = "看看 `" + localPath + "` " + caption
					if source == "local missing" {
						reason = "visual_local_path_unavailable"
					} else if err := os.WriteFile(filepath.Join(media.workspace, localPath), []byte(fixture), 0600); err != nil {
						t.Fatal(err)
					}
				case "document caption", "document malformed", "document unavailable":
					msg.Document, msg.Caption = doc, "看图 "+caption
					if source == "document malformed" {
						reason = "visual_photo_format"
					}
					if source == "document unavailable" {
						reason = "visual_document_unavailable"
					}
				case "document reply":
					old := update(1, 16, key.ThreadID, key.ChatID, user, "").Message
					old.Document, old.Caption = doc, "Do not reuse my old caption"
					msg.Text, msg.ReplyToMessage = "看看这张图 "+caption, old
				case "document only":
					msg.Document, msg.Caption, question = doc, "看图", ""
				}
				_, item, ok := route(msg, key.ChatID, user, 100, "", nil)
				if !ok || !item.blocksFollowUps(nil) || item.text != question ||
					(isLocal && item.localVisualPath != localPath) ||
					(!isLocal && item.visualDocument == nil) {
					t.Fatal("explicit file input did not route as its own turn")
				}
				content := fixture
				if source == "document malformed" {
					content = "not an image"
				}
				downloads := 0
				media.http = &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
					downloads++
					if r.Method != http.MethodGet || r.URL.Host != "bot-api.invalid" || !strings.HasSuffix(r.URL.Path, "/documents/test.bin") {
						t.Error("unexpected file transport")
					}
					w := httptest.NewRecorder()
					io.WriteString(w, content)
					return w.Result(), nil
				})}
				getFile := 0
				var notice string
				b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch method {
					case "setMessageReaction", "sendChatAction":
						telegramOK(w, true)
					case "getFile":
						getFile++
						if r.FormValue("file_id") != doc.FileID {
							t.Error("unexpected Telegram file selected")
						}
						path := "documents/test.bin"
						if source == "document unavailable" {
							path = "../invalid"
						}
						telegramOK(w, models.File{FilePath: path, FileSize: int64(len(content))})
					case "sendMessage":
						notice = r.FormValue("text")
						checkAttachmentTopic(t, method, r, key)
						telegramOK(w, models.Message{ID: 50})
					case "sendRichMessage":
						if reason != "" {
							t.Error("failed explicit image produced a model reply")
						}
						checkAttachmentTopic(t, method, r, key)
						telegramOK(w, models.Message{ID: 50})
					default:
						t.Errorf("unexpected Bot method %s", method)
						w.WriteHeader(http.StatusBadRequest)
					}
					return w.Result(), nil
				})
				done := make(chan struct{})
				go func() {
					defer close(done)
					serveTurn(ctx, b, key, conversation.New(provider, history, key), newTopicInbox(), item, zap.NewNop(), media, nil)
				}()
				select {
				case request := <-requests:
					if reason != "" {
						request.reply <- tickerTestResponse{fail: true}
						t.Fatal("failed explicit file reached the model")
					}
					want := []tickerTestItem{{kind: "user", text: question}, {kind: "image"}}
					if !slices.Equal(request.items, want) {
						t.Errorf("wrong model input: %+v", request.items)
					}
					request.reply <- tickerTestResponse{text: "Synthetic description"}
				case <-done:
					if reason == "" {
						t.Fatal("turn ended before model received the image")
					}
				case <-ctx.Done():
					t.Fatal("model request timed out")
				}
				waitTicker(t, ctx, done)
				wantLookups, wantDownloads := 1, 1
				if isLocal {
					wantLookups, wantDownloads = 0, 0
				} else if source == "document unavailable" {
					wantDownloads = 0
				}
				if getFile != wantLookups || downloads != wantDownloads {
					t.Fatalf("wrong Telegram calls: got %d lookups and %d downloads", getFile, downloads)
				}
				_, rows := loadContextTestTurns(t, history, key)
				if reason != "" {
					if len(rows) != 0 || !strings.HasSuffix(notice, " · "+reason) || strings.Contains(notice, localPath) ||
						(source == "document unavailable" && !strings.Contains(notice, "图片文件")) {
						t.Fatalf("expected a fixed file failure and no history, got %q", notice)
					}
					return
				}
				wantCaption := ""
				if question != "" {
					wantCaption = "\n\n" + question
				}
				if len(rows) != 1 || !rows[0].HasInitialImage || !strings.HasPrefix(rows[0].User, "image://") ||
					rows[0].User != "image://"+conversation.InitialImageID(rows[0].User)+wantCaption || strings.Contains(rows[0].User, localPath) ||
					strings.Contains(rows[0].User, "base64,") || rows[0].Assistant != "Synthetic description" {
					t.Fatal("history did not keep a typed reference and the current question only")
				}
				if _, err := os.Stat(filepath.Join(media.workspace, "media", "inbound")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("visual file used ordinary inbound staging: %v", err)
				}
			})
		}
	}
}

func TestVisualDocumentRequiresDirectOwnInTopicRequest(t *testing.T) {
	const chat, user, topic = -124, 861, 43
	for _, tc := range []struct {
		name string
		edit func(*models.Message, *models.Message)
		want bool
	}{
		{"own document reply", func(m, target *models.Message) { m.ReplyToMessage = target }, true},
		{"different topic", func(m, target *models.Message) { target.MessageThreadID++; m.ReplyToMessage = target }, false},
		{"different chat", func(m, target *models.Message) { target.Chat.ID--; m.ReplyToMessage = target }, false},
		{"different sender", func(m, target *models.Message) { target.From.ID++; m.ReplyToMessage = target }, false},
		{"forwarded document target", func(m, target *models.Message) {
			target.ForwardOrigin = &models.MessageOrigin{}
			m.ReplyToMessage = target
		}, false},
		{"external reply", func(m, target *models.Message) {
			m.ReplyToMessage = target
			m.ExternalReply = &models.ExternalReplyInfo{}
		}, false},
		{"ordinary document", func(m, target *models.Message) { m.Document, m.Caption = target.Document, "test.png" }, false},
		{"forwarded caption", func(m, target *models.Message) {
			m.Document, m.Caption = target.Document, "看图"
			m.ForwardOrigin = &models.MessageOrigin{}
		}, false},
		{"quoted caption", func(m, target *models.Message) {
			m.Document, m.Caption = target.Document, "看图"
			m.CaptionEntities = []models.MessageEntity{{Type: models.MessageEntityTypeBlockquote}}
		}, false},
		{"quoted reply", func(m, target *models.Message) {
			m.ReplyToMessage = target
			m.Quote = &models.TextQuote{Text: "quoted"}
		}, false},
		{"metadata is just text", func(m, _ *models.Message) { m.Text = `{"caption":"看图","path":"test.png"}` }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := update(1, 7, topic, chat, user, "看图").Message
			target := update(1, 6, topic, chat, user, "").Message
			target.Document = &models.Document{FileID: "document", FileName: "test.png"}
			tc.edit(msg, target)
			_, item, ok := route(msg, chat, user, 100, "", nil)
			if !ok || (item.visualDocument != nil) != tc.want || item.localVisualPath != "" {
				t.Fatal("wrong visual provenance decision")
			}
		})
	}
}

func TestVisualLocalSyntaxRequiresDirectIntent(t *testing.T) {
	const chat, user, topic = -124, 861, 43
	for _, tc := range []struct {
		text, path, question string
	}{
		{"看图 nested/fixture.PNG", "nested/fixture.PNG", ""},
		{"看看 /workspace/fixture.png", "/workspace/fixture.png", ""},
		{"看看 `fixture image.png` 这是什么", "fixture image.png", "这是什么"},
		{"fixture.png", "", ""},
		{"看图 fixture.png extra", "", ""},
		{"看看 https://fixture.invalid/file.png", "", ""},
	} {
		msg := update(1, 7, topic, chat, user, tc.text).Message
		msg.ReplyToMessage = update(1, 6, topic, chat, user, "ordinary text with file.png").Message
		_, item, ok := route(msg, chat, user, 100, "", nil)
		if !ok || item.localVisualPath != tc.path || (tc.path != "" && item.text != tc.question) {
			t.Errorf("unexpected direct visual result for %q", tc.text)
		}
		msg.ForwardOrigin = &models.MessageOrigin{}
		_, item, _ = route(msg, chat, user, 100, "", nil)
		if item.localVisualPath != "" {
			t.Errorf("forwarded text activated local visual input for %q", tc.text)
		}
	}
}
