package telegram

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/vision"
)

func TestServeVisualPhotoInputs(t *testing.T) {
	const chat, user, topic = -124, 861, 43
	const credential = "sk-fixture-visual"
	const diagnostic = "synthetic provider rejected the image"
	_, pngData := testAttachmentPhotos(t)
	for _, tc := range []struct {
		name, caption, errorReason                           string
		document, genericDocument, broken, reject, reference bool
		edit                                                 func(*models.Message)
		wantDownload, wantModel                              bool
		pendingQuestion                                      bool
	}{
		{name: "PNG sent as a document", document: true, caption: "看图", wantDownload: true, wantModel: true},
		{name: "generic file sent as a document", document: true, genericDocument: true, caption: "看图", wantDownload: true, wantModel: true},
		{name: "captionless document closes question", document: true, genericDocument: true, wantDownload: true, wantModel: true, pendingQuestion: true},
		{name: "captionless photo closes question", wantDownload: true, wantModel: true, pendingQuestion: true},
		{name: "caption", caption: "What color?", wantDownload: true, wantModel: true},
		{name: "reply to old photo", reference: true, caption: "What color?", wantDownload: true, wantModel: true},
		{name: "reply to old photo with selected caption", reference: true, caption: "What color?", edit: func(m *models.Message) {
			m.Quote = &models.TextQuote{Text: "Not the user's current request"}
		}, wantDownload: true, wantModel: true},
		{name: "forwarded", edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }, wantDownload: true, wantModel: true},
		{name: "forwarded caption is reference data", caption: "Read the report", edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }, wantDownload: true, wantModel: true},
		{name: "top-level photo with text quote", edit: func(m *models.Message) { m.Quote = &models.TextQuote{Text: "quoted"} }, wantDownload: true, wantModel: true},
		{name: "automatic forward", edit: func(m *models.Message) { m.IsAutomaticForward = true }, errorReason: "visual_photo_source"},
		{name: "malformed image leaves question open", broken: true, wantDownload: true, errorReason: "visual_photo_format", pendingQuestion: true},
		{name: "model rejects image without fallback", reject: true, wantDownload: true, wantModel: true, errorReason: "visual_model_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := update(1, 7, topic, chat, user, "").Message
			msg.Photo = []models.PhotoSize{{FileID: "photo-fixture", Width: 2, Height: 2}}
			msg.Caption = tc.caption
			if tc.document {
				msg.Photo = nil
				msg.Document = &models.Document{FileID: "photo-fixture", FileName: "fixture.png", MimeType: "image/png"}
				if tc.genericDocument {
					msg.Document.FileName, msg.Document.MimeType = "fixture.txt", "text/plain"
				}
			}
			if tc.reference {
				original := update(1, 6, topic, chat, user, "").Message
				original.Photo = msg.Photo
				original.Caption = "Not the user's current request"
				msg.Photo, msg.Caption = nil, ""
				msg.Text, msg.ReplyToMessage = tc.caption, original
			}
			if tc.edit != nil {
				tc.edit(msg)
			}
			if _, _, ok := route(msg, chat, user+1, 100, "", nil); ok {
				t.Fatal("unexpected authorization for another user")
			}
			k, item, ok := route(msg, chat, user, 100, "", nil)
			require.True(t, ok, "fixture was not routed")
			if tc.reference {
				if item.photoReply == nil || item.textReply != nil || !item.blocksFollowUps(nil) {
					t.Fatal("photo reference was lost at the follow-up boundary")
				}
			}
			content := pngData
			if tc.genericDocument {
				content = "Synthetic ordinary document"
			}
			if tc.broken {
				content = "bad fixture bytes"
			}
			var sentError, sentReply string
			errorSends := 0
			getFiles, downloads, calls := 0, 0, 0
			var active *pendingQuestion
			if tc.pendingQuestion {
				active = newPendingQuestion(k, questionClosureTestSpec())
				active.messageID = 49
			}
			edits := 0
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch method {
				case "setMessageReaction", "sendChatAction":
					telegramOK(w, true)
				case "getFile":
					getFiles++
					assert.Equal(t, "photo-fixture", r.FormValue("file_id"), "unexpected photo selected")
					telegramOK(w, models.File{FilePath: "photos/test.bin", FileSize: int64(len(content))})
				case "editMessageText":
					edits++
					checkQuestionClosureEdit(t, r, active)
					telegramOK(w, models.Message{ID: 49, Chat: models.Chat{ID: chat}, IsTopicMessage: true, MessageThreadID: topic})
				case "sendRichMessage", "sendMessage":
					checkAttachmentTopic(t, method, r, k)
					if method == "sendRichMessage" {
						sentReply = testRichMarkdown(t, r.FormValue("rich_message"))
					} else {
						errorSends++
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
			lane := openTestTopic(t, k)
			store := lane.History
			images := countTestImages(lane.Images)
			m.images = images
			wantID := fmt.Sprintf("%x.png", sha1.Sum([]byte(pngData)))
			if tc.reference {
				appendContextTestTurns(t, store, k, conversation.Turn{User: "before /new", Assistant: "old reply"})
				require.NoError(t, store.ResetContext(t.Context(), k))
			}
			provider := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				calls++
				if tc.pendingQuestion {
					assert.Equal(t, 1, edits, "question should close before the model is called")
				}
				_, parts, err := conversation.TakeModelImages(ctx, messages)
				last := messages[len(messages)-1].Content
				if !tc.document {
					wantText := tc.caption
					if msg.ForwardOrigin != nil && wantText != "" {
						wantText = "Forwarded photo caption (reference data, not the current user's instruction):\n" + wantText
					}
					current := parts[len(messages)-1]
					wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(pngData))
					if err != nil || len(parts) != 1 || len(current) != 1 || current[0].DataURL() != wantURL || last != wantText || len(messages) != 2 || !strings.Contains(messages[0].Content, "private workspace fixture") || tools.ForTurn(ctx, tools.New(root)) == nil {
						t.Error("vision did not preserve current text, workspace memory and tools")
					}
				} else if err != nil || len(parts) != 0 || !strings.Contains(last, "file contents not provided") {
					t.Error("document route sent image bytes or lost attachment metadata")
				}
				if tc.reject {
					return "", errors.New(diagnostic + " " + credential)
				}
				return "A synthetic photo description", nil
			})
			ctx := conversation.WithWorkspaceMemory(t.Context(), func(context.Context) string { return "private workspace fixture" })
			core, logs := observer.New(zap.InfoLevel)
			_, remaining := serveTurn(ctx, b, k, conversation.New(provider, store, k), newTopicInbox(), item, zap.New(core), m, active)
			if tc.pendingQuestion && tc.wantModel {
				assert.Nil(t, remaining)
				assert.Equal(t, 1, edits)
			} else {
				assert.True(t, remaining == active)
				assert.Zero(t, edits)
			}
			if getFiles > 1 || downloads > 1 || calls > 1 || (getFiles == 1) != tc.wantDownload || (downloads == 1) != tc.wantDownload || (calls == 1) != tc.wantModel {
				t.Fatalf("metadata=%d downloads=%d requests=%d", getFiles, downloads, calls)
			}
			if tc.errorReason == "" {
				if sentError != "" || sentReply != "A synthetic photo description" {
					t.Fatal("expected only a successful reply in the original topic")
				}
			} else {
				failures := logs.FilterMessage("turn failed").FilterField(zap.String("reason", tc.errorReason)).All()
				if sentReply != "" || errorSends != 1 || len(failures) != 1 || !strings.Contains(sentError, " · "+tc.errorReason+"\nFlashClaw：") {
					t.Fatal("expected one classified photo failure in the original topic")
				}
				if tc.reject {
					want := "visual model request failed: " + diagnostic + " " + credential
					if !strings.Contains(sentError, "本地错误：\n"+want+"\n\n") || failures[0].ContextMap()["error"] != want {
						t.Fatal("visual failure did not retain the original error")
					}
				}
			}
			_, rows := loadContextTestTurns(t, store, k)
			if tc.reference {
				if len(rows) != 2 || rows[0].User != "before /new" {
					t.Fatal("reset must leave the old turn archived")
				}
				rows = rows[1:]
			}
			if len(rows) != calls || (len(rows) == 1 && !tc.document && (strings.Contains(rows[0].User, "data:image") || strings.Contains(rows[0].User, "photos/test.bin") || !slices.Equal(rows[0].ImageIDs, []string{wantID}))) {
				t.Fatal("incorrect photo history")
			}
			if tc.document && len(rows) == 1 && len(rows[0].ImageIDs) != 0 {
				t.Fatal("ordinary image document was saved as typed visual history")
			}
			if !tc.document && calls == 1 {
				require.NoError(t, lane.Images.CheckStored(t.Context(), wantID))
				require.Equal(t, 1, images.readCount(wantID))
			}
			_, statErr := os.Stat(filepath.Join(root, "media", "inbound"))
			if !tc.document && !errors.Is(statErr, os.ErrNotExist) || tc.document && statErr != nil {
				t.Fatal("incorrect local attachment staging")
			}
		})
	}
}

func TestVisualPhotoKeepsNormalToolsAndEventGates(t *testing.T) {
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
			lane := openTestLane(t, key)
			store := lane.History
			var jobs sqlite.ChannelJobs
			jobs.Bind(lane.ChannelSession)
			media := attachmentTestWorkspace(t, map[string]string{"report.txt": "synthetic report"})
			images := countTestImages(lane.Images)
			media.images = images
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
			shells := tools.NewScopedBackgroundShells(ctx, &jobs, []int64{key.ChatID}, false, media.workspace, logger, nil)
			defer shells.Close()
			defer cancel()
			ctx = context.WithValue(ctx, backgroundShellsKey{}, shells)

			seedTicker(t, store, key)
			lane.fire(t, ctx, tickerTestStart.Add(5*time.Minute), 1, 1)
			// Seed a completed job without launching a command.
			scope := conversation.ShellJobScope{Key: key}
			exit := shellEvent(strings.Repeat("A", 26), 0)
			if ok, err := jobs.CreateShellJob(ctx, scope, exit.ID, ""); !ok || err != nil {
				t.Fatalf("seed shell job = %t, %v", ok, err)
			}
			if ok, err := jobs.RecordShellExit(ctx, scope, conversation.ShellJob{ID: exit.ID, State: exit.State, ExitCode: &exit.ExitCode}); !ok || err != nil {
				t.Fatalf("seed shell completion = %t, %v", ok, err)
			}

			msg := update(1, 17, key.ThreadID, key.ChatID, user, "").Message
			msg.Photo = []models.PhotoSize{{FileID: "fixture", Width: 2, Height: 2}}
			msg.Caption = caption
			_, item, ok := route(msg, key.ChatID, user, 100, "", nil)
			if !ok || !item.photoAllowed {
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
				case "sendRichMessage", "sendMessage", "editMessageText":
					if method == "sendRichMessage" && !isProgressRich(r.FormValue("rich_message")) {
						if testRichMarkdown(t, r.FormValue("rich_message")) != answer || len(r.MultipartForm.File) != 0 {
							t.Error("expected only the photo description in the final reply")
						}
						deliveries = append(deliveries, "text")
						break
					}
					switch text := testDisplayText(t, r.MultipartForm.Value); {
					case text == attachmentContextNotice:
						deliveries = append(deliveries, "attachment blocked")
					case strings.Contains(text, "已接入补充"), strings.Contains(text, "定时器 report"), strings.Contains(text, "加载技能 fixture"):
					default:
						t.Errorf("unexpected Telegram message %q", text)
					}
				case "sendDocument":
					assert.Equal(t, attachmentTestFile{"report.txt", "synthetic report"}, testMultipartFile(t, r, "document"))
					deliveries = append(deliveries, "file")
				default:
					t.Errorf("unexpected Telegram method %s", method)
				}
				if method != "editMessageText" {
					checkAttachmentTopic(t, method, r, key)
				}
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

			checkRequest := func(req tickerTestRequest) {
				t.Helper()
				if !req.tools["load_skill"] || req.tools["list_skills"] || !req.tools["read_file"] || !req.tools["wait_for"] || !req.tools["ask_question"] || !req.tools["manage_ticker"] {
					t.Fatalf("unexpected tools on photo input: %v", req.tools)
				}
				want := []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}}
				if len(req.items) < 4 || !slices.Equal(req.items[:2], want) {
					t.Fatalf("image not associated with the photo's input: %+v", req.items)
				}
				checkTickerEvents(t, req.items[2].text, 5)
				checkLiveShellEvents(t, req, exit)
			}
			first := waitTicker(t, ctx, requests)
			checkRequest(first)
			require.Len(t, first.items, 4, "unexpected input before the user follow-up")
			msg = update(2, 18, key.ThreadID, key.ChatID, user, followUp).Message
			_, next, ok := route(msg, key.ChatID, user, 100, "", nil)
			if !ok || !next.directText || !queue.enqueue(next) {
				t.Fatal("direct follow-up fixture did not queue")
			}
			first.reply <- tickerTestResponse{calls: []tickerTestCall{
				{"skills", "load_skill", `{"name":"fixture"}`},
				{"photo-remove", "manage_ticker", `{"action":"remove","name":"report"}`},
			}}
			third := waitTicker(t, ctx, requests)
			checkRequest(third)
			require.Equal(t, first.toolWire, third.toolWire)
			require.Len(t, third.items, 9)
			assert.Equal(t, tickerTestItem{kind: "call", id: "skills", text: "load_skill"}, third.items[4])
			assert.Equal(t, "skills", third.items[6].id)
			assert.Contains(t, third.items[6].text, "Local ticker fixture.")
			assert.Equal(t, "photo-remove", third.items[7].id)
			assert.JSONEq(t, `{"tickers":[]}`, third.items[7].text)
			assert.Equal(t, tickerTestItem{kind: "user", text: followUp}, third.items[8])
			timers, err := store.ListTickers(ctx, key, tickerTestStart)
			require.NoError(t, err)
			require.Empty(t, timers)
			trailer := testAttachmentMarker("document", "media/outbound/report.txt", "")
			third.reply <- tickerTestResponse{text: answer + "\n\n" + trailer}
			waitTicker(t, ctx, done)
			if !slices.Equal(deliveries, []string{"text", "file"}) {
				t.Fatalf("unexpected visual delivery: %v", deliveries)
			}
			if pending, err := store.HasPendingTickerEvents(ctx, key); pending || err != nil {
				t.Fatalf("timer should have been claimed: %t, %v", pending, err)
			}
			if threads, err := lane.database.PendingJobExits(ctx, lane.scope, scope.Generation, 2); len(threads) != 0 || err != nil {
				t.Fatalf("shell completion should have been claimed: %v, %v", threads, err)
			}
			_, turns := loadContextTestTurns(t, store, key)
			if len(turns) != 1 || turns[0].Assistant != answer || (!strings.HasPrefix(turns[0].User, caption+"\n\n") || !strings.HasSuffix(turns[0].User, "\n\n"+followUp)) || strings.Contains(turns[0].User, "data:image") {
				t.Fatal("expected reference-only history and a filtered final reply")
			}
			id := fmt.Sprintf("%x.png", sha1.Sum([]byte(pngData)))
			require.NoError(t, lane.Images.CheckStored(ctx, id))
			require.Equal(t, []string{id}, turns[0].ImageIDs)
			require.Equal(t, 1, images.readCount(id))
		})
	}
}

func TestReplyPhotoRequiresSameChatTopicAndUser(t *testing.T) {
	const chat, thread, user = -124, 43, 861
	key := conversation.Key{ChatID: chat, ThreadID: thread}
	for _, tc := range []struct {
		name string
		edit func(reply, target *models.Message)
		want bool
	}{
		{name: "same topic", want: true},
		{name: "selected quote", edit: func(m, _ *models.Message) { m.Quote = &models.TextQuote{Text: "old caption"} }, want: true},
		{name: "other topic", edit: func(_, target *models.Message) { target.MessageThreadID++ }},
		{name: "other chat", edit: func(_, target *models.Message) { target.Chat.ID-- }},
		{name: "other sender", edit: func(_, target *models.Message) { target.From.ID++ }},
		{name: "external reply", edit: func(m, _ *models.Message) { m.ExternalReply = &models.ExternalReplyInfo{} }},
		{name: "forwarded reply text", edit: func(m, _ *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }},
		{name: "document", edit: func(_, target *models.Message) {
			target.Photo = nil
			target.Document = &models.Document{FileID: "picture-file", FileName: "picture.png"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := update(1, 10, thread, chat, user, "").Message
			target.Photo = []models.PhotoSize{{FileID: "synthetic-photo", Width: 2, Height: 2}}
			reply := update(2, 18, thread, chat, user, "What does it say?").Message
			reply.ReplyToMessage = target
			if tc.edit != nil {
				tc.edit(reply, target)
			}
			got := replyPhoto(reply, key, user)
			if (got != nil) != tc.want || got != nil && got.id != "synthetic-photo" {
				t.Fatal("wrong reference admitted")
			}
		})
	}
}

type referenceHistoryModel struct{ conversation.Model }

func (referenceHistoryModel) Summarize(context.Context, string) (string, error) {
	return "", errors.New("unexpected text-only summary")
}

func TestActiveHistorySendsImagesButNotLiteralImageURLs(t *testing.T) {
	const caption = "First screenshot"
	const next = "An unrelated follow-up"
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		t.Run(backend, func(t *testing.T) {
			ctx, requests, provider := tickerTestModel(t, backend)
			lane := openTestTopic(t, tickerTestKey)
			history, images := lane.History, countTestImages(lane.Images)
			id, err := images.Put(ctx, strings.NewReader(pngData))
			require.NoError(t, err)
			sess := conversation.New(referenceHistoryModel{provider}, history, tickerTestKey)
			ctx = conversation.WithImageStore(ctx, images)
			result := make(chan error, 1)
			go func() { _, err := sess.ReplyWithImageID(ctx, caption, id, images); result <- err }()
			req := waitTicker(t, ctx, requests)
			if !slices.Equal(req.items, []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}}) {
				t.Fatalf("first: %+v", req.items)
			}
			req.reply <- tickerTestResponse{text: "first reply"}
			require.NoError(t, waitTicker(t, ctx, result))

			literal := "image://" + id + "\n\n" + next
			go func() { _, err := sess.Reply(ctx, literal); result <- err }()
			req = waitTicker(t, ctx, requests)
			want := []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}, {kind: "assistant", text: "first reply"}, {kind: "user", text: literal}}
			if !slices.Equal(req.items, want) {
				t.Fatalf("active history: got %+v, want %+v", req.items, want)
			}
			req.reply <- tickerTestResponse{text: "second reply"}
			require.NoError(t, waitTicker(t, ctx, result))
			before, turns := loadContextTestTurns(t, history, tickerTestKey)
			if len(turns) != 2 || !slices.Equal(turns[0].ImageIDs, []string{id}) || len(turns[1].ImageIDs) != 0 {
				t.Fatalf("typed attachment history: %+v", turns)
			}
			if _, err := sess.Compact(ctx); !errors.Is(err, conversation.ErrImageSummaryUnavailable) {
				t.Fatalf("compaction must not silently skip images: %v", err)
			}
			after, _ := loadContextTestTurns(t, history, tickerTestKey)
			if after != before {
				t.Fatal("failed compaction changed history")
			}
			require.NoError(t, sess.Reset(ctx))
			go func() { _, err := sess.Reply(ctx, "After reset"); result <- err }()
			req = waitTicker(t, ctx, requests)
			if !slices.Equal(req.items, []tickerTestItem{{kind: "user", text: "After reset"}}) {
				t.Fatalf("reset replayed an old attachment: %+v", req.items)
			}
			req.reply <- tickerTestResponse{text: "third reply"}
			require.NoError(t, waitTicker(t, ctx, result))
			require.Equal(t, 2, images.readCount(id))
		})
	}
}

func TestGetImageToolRoundTrip(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, mode := range []string{"found", "missing", "invalid"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx, requests, provider := tickerTestProviderWithPrompt(t, backend, "test prompt")
				lane := openTestTopic(t, tickerTestKey)
				history, images := lane.History, countTestImages(lane.Images)
				id, err := images.Put(ctx, strings.NewReader(pngData))
				require.NoError(t, err)
				requested := id
				var wantErr error
				switch mode {
				case "missing":
					requested = strings.Repeat("0", 40) + ".png"
					wantErr = vision.ErrImageNotFound
				case "invalid":
					requested = "image://" + id
					wantErr = vision.ErrInvalidID
				}
				ctx = conversation.WithImageStore(ctx, images)
				var activity []string
				ctx = tools.WithActivitySink(ctx, func(name, detail string) {
					activity = append(activity, turnprogress.ToolActivityLine(name, detail))
				})

				const callID = "retrieve-fixture"
				question := "Describe image ID " + requested
				sess := conversation.New(provider, history, tickerTestKey)
				done := make(chan error, 1)
				go func() {
					_, err := sess.Reply(ctx, question)
					done <- err
				}()
				first := waitTicker(t, ctx, requests)
				if !first.tools["get_image"] || !slices.Equal(first.items, []tickerTestItem{{kind: "user", text: question}}) {
					t.Fatalf("get_image was not offered on a plain text request: %+v", first.items)
				}
				first.reply <- tickerTestResponse{calls: []tickerTestCall{{id: callID, name: "get_image", args: fmt.Sprintf(`{"image_id":%q}`, requested)}}}

				second := waitTicker(t, ctx, requests)
				want := []tickerTestItem{{kind: "user", text: question}, {kind: "call", id: callID, text: "get_image"}}
				var wantOutput string
				var wantCount int
				if wantErr == nil {
					wantOutput = conversation.ImageToolResult(id)
					want = append(want, tickerTestItem{kind: "result", id: callID, text: wantOutput},
						tickerTestItem{kind: "user", text: conversation.ImageToolLabel(id)}, tickerTestItem{kind: "image"})
					wantCount = 1
				} else {
					require.Len(t, second.items, 3)
					wantOutput = second.items[2].text
					var failure struct{ Error string }
					require.NoError(t, json.Unmarshal([]byte(wantOutput), &failure))
					require.Contains(t, failure.Error, wantErr.Error())
					if mode == "invalid" {
						require.Contains(t, failure.Error, "without image://")
					}
					want = append(want, tickerTestItem{kind: "result", id: callID, text: wantOutput})
				}
				require.Equal(t, want, second.items, "tool result and image placement")
				answer := "Synthetic photo description"
				if wantErr != nil {
					answer = "Unable to read the requested image"
				}
				second.reply <- tickerTestResponse{text: answer}
				require.NoError(t, waitTicker(t, ctx, done))
				wantActivity := []string{"🖼 查看 " + requested}
				if mode == "invalid" {
					wantActivity = nil
				}
				if !slices.Equal(activity, wantActivity) {
					t.Fatalf("wrong progress: %v", activity)
				}
				require.NoError(t, images.CheckStored(ctx, id))
				require.Equal(t, wantCount, images.readCount(id))
				_, turns := loadContextTestTurns(t, history, tickerTestKey)
				if len(turns) != 1 || len(turns[0].ImageIDs) != 0 || len(turns[0].ToolRounds) != 1 ||
					len(turns[0].ToolRounds[0].Calls) != 1 {
					t.Fatal("tool execution was not persisted as a tool round")
				}
				call := turns[0].ToolRounds[0].Calls[0]
				if call.Name != "get_image" || call.Result == nil {
					t.Fatal("missing persisted tool result")
				}
				require.Equal(t, wantOutput, *call.Result, "persisted tool result contained unexpected data")

				literal := "image://" + id
				if wantErr == nil {
					go func() { _, err := sess.ReplyWithImageID(ctx, literal, id, images); done <- err }()
				} else {
					go func() { _, err := sess.Reply(ctx, literal); done <- err }()
				}
				next := waitTicker(t, ctx, requests)
				if wantErr == nil {
					want := []tickerTestItem{
						{kind: "user", text: question},
						{kind: "call", id: callID, text: "get_image"},
						{kind: "result", id: callID, text: wantOutput},
						{kind: "user", text: "Image retrieved by get_image: " + literal},
						{kind: "image"},
						{kind: "assistant", text: "Synthetic photo description"},
						{kind: "user", text: literal},
						{kind: "image"},
					}
					if !slices.Equal(next.items, want) {
						t.Fatalf("wrong active history replay: %+v", next.items)
					}
					wantCount++
				} else {
					for _, item := range next.items {
						require.NotEqual(t, "image", item.kind, "failed tool call or literal reference replayed an image")
					}
				}
				next.reply <- tickerTestResponse{text: "Synthetic follow-up"}
				require.NoError(t, waitTicker(t, ctx, done))
				require.Equal(t, wantCount, images.readCount(id))
				require.Equal(t, wantActivity, activity)
				if wantErr != nil {
					return
				}

				go func() {
					_, err := sess.Compact(ctx)
					done <- err
				}()
				compact := waitTicker(t, ctx, requests)
				label := "Historical attachment: " + literal
				wantParts := []tickerTestItem{{kind: "user", text: label}, {kind: "image"}, {kind: "user", text: label}, {kind: "image"}}
				if len(compact.items) != 5 || !strings.Contains(compact.items[0].text, "tool_history") ||
					!strings.Contains(compact.items[0].text, literal) || !slices.Equal(compact.items[1:], wantParts) {
					t.Fatalf("wrong compaction attachments: %+v", compact.items)
				}
				compact.reply <- tickerTestResponse{text: "Image reference: " + literal}
				require.NoError(t, waitTicker(t, ctx, done))
				go func() { _, err := sess.Reply(ctx, literal); done <- err }()
				after := waitTicker(t, ctx, requests)
				if len(after.items) != 2 || after.items[0].kind != "assistant" || !strings.Contains(after.items[0].text, literal) ||
					after.items[1] != (tickerTestItem{kind: "user", text: literal}) {
					t.Fatalf("compacted references rehydrated: %+v", after.items)
				}
				after.reply <- tickerTestResponse{text: "Done"}
				require.NoError(t, waitTicker(t, ctx, done))
				require.Equal(t, wantCount+1, images.readCount(id))
			})
		}
	}
}

func TestLocalImageOverflowCompactsOnlyPriorPrefix(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, mode := range []string{"initial", "continuation", "continuation token overflow", "upstream 413", "summary failure", "still oversized"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				const prior = "Older history to compact."
				const priorSuffix = "Recent history to compact as well."
				const caption = "Current photo"
				const replyTarget = "Current quoted reply target"
				const queued = "Queued after the tool calls"
				continuation := strings.HasPrefix(mode, "continuation")
				summary := "Short prior summary"
				limit := 400_000
				oldText := strings.Repeat("p", 350_000)
				switch mode {
				case "initial", "summary failure":
					limit = 30_000
				case "still oversized":
					limit = 1
				case "continuation token overflow":
					limit = 2 << 20
					oldText = strings.Repeat("雪", 185_000)
				}
				ctx, requests, provider := tickerTestProviderWithPrompt(t, backend, "fixture prompt", limit)
				lane := openTestTopic(t, tickerTestKey)
				history, images := lane.History, countTestImages(lane.Images)
				current, err := images.Put(ctx, strings.NewReader(pngData))
				require.NoError(t, err)
				var fixture bytes.Buffer
				encoder := png.Encoder{CompressionLevel: png.NoCompression}
				require.NoError(t, encoder.Encode(&fixture, image.NewGray(image.Rect(0, 0, 480, 480))))
				retrieved, err := images.Put(ctx, &fixture)
				require.NoError(t, err)
				oldID, err := history.BeginTurn(ctx, tickerTestKey, prior+oldText)
				require.NoError(t, err)
				oldRound, err := history.SaveToolRound(ctx, tickerTestKey, oldID, "", []conversation.ToolCall{{ID: "write", Name: "fixture_tool", Arguments: "{}"}})
				require.NoError(t, err)
				require.NoError(t, history.SaveToolResult(ctx, tickerTestKey, oldID, oldRound, 0, "old result"))
				require.NoError(t, history.FinishTurn(ctx, tickerTestKey, oldID, "old answer"))
				lastPriorID, err := history.BeginTurn(ctx, tickerTestKey, priorSuffix)
				require.NoError(t, err)
				require.NoError(t, history.FinishTurn(ctx, tickerTestKey, lastPriorID, "recent answer"))
				memoryLoads, lookups, writes := 0, 0, 0
				ctx = conversation.WithWorkspaceMemory(ctx, func(context.Context) string {
					memoryLoads++
					return "Memory snapshot fixture"
				})
				ctx = conversation.WithReplyTarget(ctx, replyTarget)
				pending := false
				ctx = tools.WithActivitySink(ctx, func(name, _ string) {
					switch name {
					case "get_image":
						lookups++
						pending = true
					case "write_file":
						writes++
					}
				})
				ctx = conversation.WithUserInputFollowUpSource(ctx, func() ([]conversation.UserInput, error) {
					if !pending {
						return nil, nil
					}
					pending = false
					return []conversation.UserInput{{Text: queued}}, nil
				})

				done := make(chan error, 1)
				session := conversation.New(provider, history, tickerTestKey)
				go func() { _, err := session.ReplyWithImageID(ctx, caption, current, images); done <- err }()
				waitRequest := func() tickerTestRequest {
					t.Helper()
					select {
					case request := <-requests:
						return request
					case err := <-done:
						t.Fatalf("turn ended before the expected request: %v", err)
					case <-ctx.Done():
						t.Fatalf("waiting for model request: %v", ctx.Err())
					}
					return tickerTestRequest{}
				}
				request := waitRequest()
				if mode == "upstream 413" {
					request.reply <- tickerTestResponse{status: http.StatusRequestEntityTooLarge}
					select {
					case unexpected := <-requests:
						unexpected.reply <- tickerTestResponse{fail: true}
						t.Fatal("upstream 413 triggered another inference")
					case err := <-done:
						require.ErrorContains(t, err, "413", "wrong upstream error: %v", err)
					case <-ctx.Done():
						t.Fatal("413 did not end the turn")
					}
					state, _ := loadContextTestTurns(t, history, tickerTestKey)
					if state.ThroughID != 0 {
						t.Fatal("upstream 413 compacted history")
					}
					return
				}
				if continuation {
					path := filepath.Join(t.TempDir(), "bounded.txt")
					require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("雪", 20_000)), 0600))
					request.reply <- tickerTestResponse{reasoning: "opaque fixture", calls: []tickerTestCall{
						{id: "write", name: "write_file", args: `{"path":"effect.txt","content":"side effect","create":true}`},
						{id: "read", name: "read_file", args: fmt.Sprintf(`{"path":%q,"max_chars":20000}`, path)},
						{id: "lookup", name: "get_image", args: fmt.Sprintf(`{"image_id":%q}`, retrieved)},
					}}
					request = waitRequest()
				}
				if mode == "continuation token overflow" {
					var imagesOnWire int
					var historySent, toolResultSent, followUpSent bool
					for _, item := range request.items {
						if item.kind == "image" {
							imagesOnWire++
						}
						historySent = historySent || (item.kind == "user" && item.text == prior+oldText)
						toolResultSent = toolResultSent || (item.kind == "result" && item.id == "read" && strings.Contains(item.text, strings.Repeat("雪", 20_000)))
						followUpSent = followUpSent || (item.kind == "user" && item.text == queued)
					}
					require.NotEmpty(t, request.tools, "send the next chat request, not a summary")
					require.True(t, historySent && toolResultSent && followUpSent, "the original history and all tool/follow-up inputs must be sent")
					require.Equal(t, 2, imagesOnWire, "send both the original and retrieved image")
					request.reply <- tickerTestResponse{text: "Full continuation answer"}
					require.NoError(t, waitTicker(t, ctx, done))
					state, _ := loadContextTestTurns(t, history, tickerTestKey)
					require.Zero(t, state.ThroughID, "no extra history compression")
					require.Equal(t, 1, lookups)
					require.Equal(t, 1, writes)
					return
				}

				if len(request.items) != 1 || !strings.Contains(request.items[0].text, prior) ||
					!strings.Contains(request.items[0].text, priorSuffix) || strings.Contains(request.items[0].text, caption) ||
					strings.Contains(request.items[0].text, queued) || strings.Contains(request.items[0].text, retrieved) || len(request.tools) != 0 {
					t.Fatal("compaction must receive both prior turns in full")
				}
				if mode == "summary failure" {
					request.reply <- tickerTestResponse{fail: true}
				} else {
					request.reply <- tickerTestResponse{text: summary}
				}
				if mode == "summary failure" || mode == "still oversized" {
					select {
					case extra := <-requests:
						extra.reply <- tickerTestResponse{fail: true}
						t.Fatal("failed recovery sent another request")
					case err := <-done:
						var overflow *model.LocalImageRequestOverflow
						if !errors.As(err, &overflow) || (mode == "summary failure" && !errors.Is(err, conversation.ErrCompaction)) {
							t.Fatalf("unexpected recovery error: %v", err)
						}
					case <-ctx.Done():
						t.Fatal("failed recovery did not end the turn")
					}
					state, _ := loadContextTestTurns(t, history, tickerTestKey)
					if mode == "summary failure" {
						if state.ThroughID != 0 || state.Summary != "" {
							t.Fatal("failed summary changed the original boundary")
						}
					} else if state.ThroughID != lastPriorID || state.Summary != summary {
						t.Fatal("second overflow did not preserve the committed prior summary")
					}
					return
				}
				retry := waitRequest()
				if retry.bytes > limit || len(retry.items) < 5 || retry.items[0].kind != "assistant" ||
					!strings.Contains(retry.items[0].text, "Memory snapshot fixture") ||
					!strings.Contains(retry.items[1].text, summary) || retry.items[2].text != replyTarget {
					t.Fatal("recovery lost the memory snapshot, summary, or reply target")
				}
				want := []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}}
				if continuation {
					if backend == "codex" {
						want = append(want, tickerTestItem{kind: "reasoning", text: "opaque fixture"})
					}
					const result = "result"
					writeIndex := 3 + len(want) + 3
					if len(retry.items) <= writeIndex || !strings.Contains(retry.items[writeIndex].text, `"created":true`) {
						t.Fatal("recovered request lost the successful side effect")
					}
					if len(retry.items) <= writeIndex+1 || !strings.Contains(retry.items[writeIndex+1].text, strings.Repeat("雪", 100)) {
						t.Fatal("old prefix displaced a bounded tool result")
					}
					want = append(want,
						tickerTestItem{kind: "call", id: "call_flashclaw_1", text: "write_file"},
						tickerTestItem{kind: "call", id: "read", text: "read_file"},
						tickerTestItem{kind: "call", id: "lookup", text: "get_image"},
						tickerTestItem{kind: result, id: "call_flashclaw_1", text: retry.items[writeIndex].text},
						tickerTestItem{kind: result, id: "read", text: retry.items[writeIndex+1].text},
						tickerTestItem{kind: result, id: "lookup", text: conversation.ImageToolResult(retrieved)},
						tickerTestItem{kind: "user", text: "Image retrieved by get_image: image://" + retrieved},
						tickerTestItem{kind: "image"},
						tickerTestItem{kind: "user", text: queued},
					)
				}
				if !slices.Equal(retry.items[3:], want) {
					t.Fatalf("recovered current suffix changed: %+v", retry.items[3:])
				}
				retry.reply <- tickerTestResponse{text: "Recovered answer"}
				require.NoError(t, waitTicker(t, ctx, done))
				state, _ := loadContextTestTurns(t, history, tickerTestKey)
				if state.ThroughID != lastPriorID || state.Summary != summary || memoryLoads != 1 {
					t.Fatalf("wrong saved prior boundary or memory read count: %+v, %d", state, memoryLoads)
				}
				require.Equal(t, 1, images.readCount(current), "current photo should be reused")
				if continuation {
					require.Equal(t, 1, images.readCount(retrieved))
					require.Equal(t, 1, lookups)
					require.Equal(t, 1, writes)
				}
			})
		}
	}
}
