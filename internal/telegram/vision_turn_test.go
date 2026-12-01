package telegram

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
)

func TestServeVisualPhotoRequiresOptInAndDirectProvenance(t *testing.T) {
	const chat, user, topic = -124, 861, 43
	jpegData, pngData := testAttachmentPhotos(t)
	for _, tc := range []struct {
		name, caption, errorReason string
		enabled, broken, reject    bool
		edit                       func(*models.Message)
		wantDownload, wantModel    bool
	}{
		{name: "default metadata only", wantDownload: true, wantModel: true},
		{name: "photo only", enabled: true, wantDownload: true, wantModel: true},
		{name: "caption", enabled: true, caption: "What color?", wantDownload: true, wantModel: true},
		{name: "forwarded", enabled: true, edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }, errorReason: "visual_photo_source"},
		{name: "quoted", enabled: true, edit: func(m *models.Message) { m.Quote = &models.TextQuote{Text: "quoted"} }, errorReason: "visual_photo_source"},
		{name: "malformed image", enabled: true, broken: true, wantDownload: true, errorReason: "visual_photo_format"},
		{name: "model rejects image without fallback", enabled: true, reject: true, wantDownload: true, wantModel: true, errorReason: "visual_model_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := update(1, 7, topic, chat, user, "").Message
			msg.Photo = []models.PhotoSize{{FileID: "photo-fixture", Width: 2, Height: 2}}
			msg.Caption = tc.caption
			if tc.edit != nil {
				tc.edit(msg)
			}
			if _, _, ok := route(msg, chat, user+1, 100, "", nil); ok {
				t.Fatal("unexpected authorization for another user")
			}
			k, item, ok := route(msg, chat, user, 100, "", nil)
			if !ok {
				t.Fatal("fixture was not routed")
			}
			content := jpegData
			if tc.enabled {
				content = pngData
			}
			if tc.broken {
				content = "bad fixture bytes"
			}
			var sentError, sentReply string
			getFiles, downloads, calls := 0, 0, 0
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
				case "getFile":
					getFiles++
					if r.FormValue("file_id") != "photo-fixture" {
						t.Error("unexpected photo selected")
					}
					telegramOK(w, models.File{FilePath: "photos/test.bin", FileSize: int64(len(content))})
				case "sendRichMessage", "sendMessage":
					checkAttachmentTopic(t, method, r, k)
					if method == "sendRichMessage" {
						sentReply = testRichMarkdown(t, r.FormValue("rich_message"))
					} else {
						sentError = r.FormValue("text")
					}
					telegramOK(w, models.Message{ID: 50, Chat: models.Chat{ID: chat}, IsTopicMessage: true, MessageThreadID: topic})
				default:
					t.Errorf("unexpected Bot API call: %s", method)
					w.WriteHeader(http.StatusBadRequest)
				}
				return w.Result(), nil
			})
			client := &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
				downloads++
				if r.Method != http.MethodGet || r.URL.Host != "bot-api.invalid" || !strings.HasSuffix(r.URL.Path, "/photos/test.bin") {
					t.Error("unexpected file download")
				}
				w := httptest.NewRecorder()
				_, _ = io.WriteString(w, content)
				return w.Result(), nil
			})}
			root := t.TempDir()
			m := newMediaTransport(root, client)
			if tc.enabled {
				m.visionChats = map[int64]bool{chat: true}
			}
			store := openContextTestStore(t)
			provider := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				calls++
				_, url, err := conversation.TakeModelImageURL(ctx, messages)
				last := messages[len(messages)-1].Content
				if tc.enabled {
					if err != nil || !strings.HasPrefix(url, "data:image/png;base64,") || last != tc.caption || len(messages) != 1 || tools.ForTurn(ctx, tools.New(root)) != nil {
						t.Error("vision did not preserve caption/isolation or did expose tools")
					}
				} else if err != nil || url != "" || !strings.Contains(last, "file contents not provided") {
					t.Error("default route sent image bytes or lost legacy metadata")
				}
				if tc.reject {
					return "", errors.New("internal provider fixture details")
				}
				return "A synthetic photo description", nil
			})
			ctx := conversation.WithWorkspaceMemory(t.Context(), func(context.Context) string { return "private workspace fixture" })
			serveTurn(ctx, b, k, conversation.New(provider, store, k), newTopicInbox(), item, zap.NewNop(), m, nil)
			if getFiles > 1 || downloads > 1 || calls > 1 || (getFiles == 1) != tc.wantDownload || (downloads == 1) != tc.wantDownload || (calls == 1) != tc.wantModel {
				t.Fatalf("metadata=%d downloads=%d requests=%d", getFiles, downloads, calls)
			}
			if tc.errorReason == "" {
				if sentError != "" || sentReply != "A synthetic photo description" {
					t.Fatal("expected only a successful reply in the original topic")
				}
			} else if sentReply != "" || !strings.HasSuffix(sentError, " · "+tc.errorReason) || strings.Contains(sentError, "internal provider fixture details") {
				t.Fatal("expected only a generic photo failure in the original topic")
			}
			_, rows := loadContextTestTurns(t, store, k)
			if len(rows) != calls || (len(rows) == 1 && tc.enabled && (strings.Contains(rows[0].User, "data:image") || strings.Contains(rows[0].User, "photos/test.bin") || !strings.Contains(rows[0].User, "pixels are not retained"))) {
				t.Fatal("incorrect photo history")
			}
			_, statErr := os.Stat(filepath.Join(root, "media", "inbound"))
			if tc.enabled && !errors.Is(statErr, os.ErrNotExist) || !tc.enabled && statErr != nil {
				t.Fatal("incorrect local attachment staging")
			}
		})
	}
}
