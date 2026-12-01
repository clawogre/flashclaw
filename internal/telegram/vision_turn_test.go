package telegram

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestVisualPhotoFollowUpDoesNotAdmitEventsOrAttachments(t *testing.T) {
	const (
		user     = 710
		caption  = "Describe this photo."
		followUp = "Also send the report as a file."
		answer   = "The photo has a transparent background."
	)
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			ctx, cancel := context.WithCancel(ctx)
			key := tickerTestKey
			store := openContextTestStore(t)
			media := attachmentTestWorkspace(t, map[string]string{"report.txt": "synthetic report"})
			media.visionChats = map[int64]bool{key.ChatID: true}
			media.http = &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Host != "bot-api.invalid" || !strings.HasSuffix(r.URL.Path, "/photos/fixture.png") {
					t.Error("unexpected photo download")
					return nil, io.ErrUnexpectedEOF
				}
				w := httptest.NewRecorder()
				_, _ = io.WriteString(w, pngData)
				return w.Result(), nil
			})}
			logger := zap.NewNop()
			ctx = withTopicTickers(ctx, store, key, func() time.Time { return tickerTestStart })
			ctx = withTopicShellCompletions(ctx, store, key)
			shells, err := tools.NewBackgroundShells(ctx, store, []int64{key.ChatID}, media.workspace, logger, nil)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			defer shells.Close()
			defer cancel()
			ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)

			seedTicker(t, store, key)
			if n, err := store.FireTickers(ctx, key.ChatID, tickerTestStart.Add(5*time.Minute), 1); n != 1 || err != nil {
				t.Fatalf("seed timer event = %d, %v", n, err)
			}
			// Seed a completed job without launching a command.
			scope := conversation.ShellJobScope{Key: key}
			exit := shellEvent(strings.Repeat("A", 26), 0)
			if ok, err := store.CreateShellJob(ctx, scope, exit.ID); !ok || err != nil {
				t.Fatalf("seed shell job = %t, %v", ok, err)
			}
			if ok, err := store.RecordShellExit(ctx, scope, conversation.ShellJob{ID: exit.ID, State: exit.State, ExitCode: &exit.ExitCode}); !ok || err != nil {
				t.Fatalf("seed shell completion = %t, %v", ok, err)
			}

			msg := update(1, 17, key.ThreadID, key.ChatID, user, "").Message
			msg.Photo = []models.PhotoSize{{FileID: "fixture", Width: 2, Height: 2}}
			msg.Caption = caption
			_, item, ok := route(msg, key.ChatID, user, 100, "", nil)
			if !ok || !item.directPhoto {
				t.Fatal("photo fixture did not route")
			}
			var deliveries []string
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
					return w.Result(), nil
				case "getFile":
					telegramOK(w, models.File{FilePath: "photos/fixture.png", FileSize: int64(len(pngData))})
					return w.Result(), nil
				case "sendRichMessage":
					if testRichMarkdown(t, r.FormValue("rich_message")) != answer || len(r.MultipartForm.File) != 0 {
						t.Error("expected only the photo description in the final reply")
					}
					deliveries = append(deliveries, "text")
				case "sendMessage":
					switch text := r.FormValue("text"); {
					case text == attachmentContextNotice:
						deliveries = append(deliveries, "attachment blocked")
					case strings.Contains(text, "已接入补充"):
					default:
						t.Errorf("unexpected Telegram message %q", text)
					}
				default:
					t.Errorf("unexpected Telegram method %s", method)
				}
				checkAttachmentTopic(t, method, r, key)
				telegramOK(w, models.Message{ID: 50})
				return w.Result(), nil
			})
			queue := newTopicInbox()
			done := make(chan struct{})
			go func() {
				defer close(done)
				serveTurn(ctx, b, key, conversation.New(provider, store, key), queue, item, logger, media, nil)
			}()
			defer func() { cancel(); <-done }()

			checkRequest := func(req tickerTestRequest, want []tickerTestItem) {
				t.Helper()
				if len(req.tools) != 0 || !slices.Equal(req.items, want) {
					t.Fatalf("unexpected visual model request: items=%+v tools=%v", req.items, req.tools)
				}
			}
			photo := []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}}
			first := waitTicker(t, ctx, requests)
			checkRequest(first, photo)
			msg = update(2, 18, key.ThreadID, key.ChatID, user, followUp).Message
			_, next, ok := route(msg, key.ChatID, user, 100, "", nil)
			if !ok || !next.directText || !queue.enqueue(next) {
				t.Fatal("direct follow-up fixture did not queue")
			}
			first.reply <- tickerTestResponse{text: "Superseded answer"}
			second := waitTicker(t, ctx, requests)
			checkRequest(second, append(photo, tickerTestItem{kind: "user", text: followUp}))
			trailer := testAttachmentMarker("document", "media/outbound/report.txt", "")
			second.reply <- tickerTestResponse{text: answer + "\n\n" + trailer}
			waitTicker(t, ctx, done)
			if !slices.Equal(deliveries, []string{"text", "attachment blocked"}) {
				t.Fatalf("unexpected visual delivery: %v", deliveries)
			}
			if pending, err := store.HasPendingTickerEvents(ctx, key); !pending || err != nil {
				t.Fatalf("timer should remain pending: %t, %v", pending, err)
			}
			if threads, err := store.PendingShellCompletionTopics(ctx, key.ChatID, 2); !slices.Equal(threads, []int{key.ThreadID}) || err != nil {
				t.Fatalf("shell completion should remain pending: %v, %v", threads, err)
			}
			_, turns := loadContextTestTurns(t, store, key)
			if len(turns) != 1 || turns[0].Assistant != answer || !strings.HasSuffix(turns[0].User, "\n\n"+caption+"\n\n"+followUp) || strings.Contains(turns[0].User, "data:image") {
				t.Fatal("expected only the photo's text record, follow-up and filtered final reply in history")
			}
		})
	}
}
