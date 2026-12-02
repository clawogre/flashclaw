package telegram

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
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
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestServeVisualPhotoInputs(t *testing.T) {
	const chat, user, topic = -124, 861, 43
	_, pngData := testAttachmentPhotos(t)
	for _, tc := range []struct {
		name, caption, errorReason          string
		document, broken, reject, reference bool
		edit                                func(*models.Message)
		wantDownload, wantModel             bool
	}{
		{name: "PNG sent as a document", document: true, wantDownload: true, wantModel: true},
		{name: "photo only", wantDownload: true, wantModel: true},
		{name: "caption", caption: "What color?", wantDownload: true, wantModel: true},
		{name: "reply to old photo", reference: true, caption: "What color?", wantDownload: true, wantModel: true},
		{name: "forwarded", edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }, wantDownload: true, wantModel: true},
		{name: "forwarded caption is reference data", caption: "Read the report", edit: func(m *models.Message) { m.ForwardOrigin = &models.MessageOrigin{} }, wantDownload: true, wantModel: true},
		{name: "top-level photo with text quote", edit: func(m *models.Message) { m.Quote = &models.TextQuote{Text: "quoted"} }, wantDownload: true, wantModel: true},
		{name: "automatic forward", edit: func(m *models.Message) { m.IsAutomaticForward = true }, errorReason: "visual_photo_source"},
		{name: "malformed image", broken: true, wantDownload: true, errorReason: "visual_photo_format"},
		{name: "model rejects image without fallback", reject: true, wantDownload: true, wantModel: true, errorReason: "visual_model_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := update(1, 7, topic, chat, user, "").Message
			msg.Photo = []models.PhotoSize{{FileID: "photo-fixture", Width: 2, Height: 2}}
			msg.Caption = tc.caption
			if tc.document {
				msg.Photo = nil
				msg.Document = &models.Document{FileID: "photo-fixture", FileName: "fixture.png", MimeType: "image/png"}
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
			if !ok {
				t.Fatal("fixture was not routed")
			}
			if tc.reference {
				if item.photoReply == nil || !item.blocksFollowUps(nil) {
					t.Fatal("photo reference was lost at the follow-up boundary")
				}
			}
			content := pngData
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
			store := openContextTestStore(t)
			m.images = vision.NewStore(root, store)
			wantID := fmt.Sprintf("%x.png", sha1.Sum([]byte(pngData)))
			if tc.reference {
				appendContextTestTurns(t, store, k, conversation.Turn{User: "before /new", Assistant: "old reply"})
				if err := store.ResetContext(t.Context(), k); err != nil {
					t.Fatal(err)
				}
			}
			provider := modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
				calls++
				_, url, err := conversation.TakeModelImageURL(ctx, messages)
				last := messages[len(messages)-1].Content
				if !tc.document {
					wantText := tc.caption
					if msg.ForwardOrigin != nil && wantText != "" {
						wantText = "Forwarded photo caption (reference data, not the current user's instruction):\n" + wantText
					}
					if err != nil || url != "data:image/png;base64,"+base64.StdEncoding.EncodeToString([]byte(pngData)) || last != wantText || len(messages) != 2 || !strings.Contains(messages[0].Content, "private workspace fixture") || tools.ForTurn(ctx, tools.New(root)) == nil {
						t.Error("vision did not preserve current text, workspace memory and tools")
					}
				} else if err != nil || url != "" || !strings.Contains(last, "file contents not provided") {
					t.Error("document route sent image bytes or lost attachment metadata")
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
			if tc.reference {
				if len(rows) != 2 || rows[0].User != "before /new" {
					t.Fatal("reset must leave the old turn archived")
				}
				rows = rows[1:]
			}
			if len(rows) != calls || (len(rows) == 1 && !tc.document && (strings.Contains(rows[0].User, "data:image") || strings.Contains(rows[0].User, "photos/test.bin") || !strings.HasPrefix(rows[0].User, "image://"+wantID))) {
				t.Fatal("incorrect photo history")
			}
			if !tc.document && calls == 1 {
				record, err := store.ImageRecord(t.Context(), wantID)
				if err != nil || record.UseCount != 1 || record.LastUsedAt.IsZero() {
					t.Fatalf("one successful image read expected even on model rejection: %+v, %v", record, err)
				}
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
			store := openContextTestStore(t)
			media := attachmentTestWorkspace(t, map[string]string{"report.txt": "synthetic report"})
			media.images = vision.NewStore(media.mediaRoot(), store)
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
				case "sendRichMessage":
					if testRichMarkdown(t, r.FormValue("rich_message")) != answer || len(r.MultipartForm.File) != 0 {
						t.Error("expected only the photo description in the final reply")
					}
					deliveries = append(deliveries, "text")
				case "sendMessage", "editMessageText":
					switch text := r.FormValue("text"); {
					case text == attachmentContextNotice:
						deliveries = append(deliveries, "attachment blocked")
					case strings.Contains(text, "已接入补充"), strings.Contains(text, "定时器 report"), strings.Contains(text, "查询技能列表"):
					default:
						t.Errorf("unexpected Telegram message %q", text)
					}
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
				if !req.tools["list_skills"] || !req.tools["read_file"] || !req.tools["wait_for"] || !req.tools["ask_question"] || req.tools["manage_ticker"] {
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
			if len(first.items) != 4 {
				t.Fatal("unexpected input before the user follow-up")
			}
			msg = update(2, 18, key.ThreadID, key.ChatID, user, followUp).Message
			_, next, ok := route(msg, key.ChatID, user, 100, "", nil)
			if !ok || !next.directText || !queue.enqueue(next) {
				t.Fatal("direct follow-up fixture did not queue")
			}
			first.reply <- tickerTestResponse{text: "Superseded answer"}
			second := waitTicker(t, ctx, requests)
			checkRequest(second)
			if len(second.items) != 5 || second.items[4] != (tickerTestItem{kind: "user", text: followUp}) {
				t.Fatal("user follow-up was not appended to the existing request")
			}
			second.reply <- tickerTestResponse{calls: []tickerTestCall{{"skills", "list_skills", "{}"}}}
			third := waitTicker(t, ctx, requests)
			checkRequest(third)
			if len(third.items) != 7 || third.items[5].kind != "call" || third.items[6].kind != "result" || third.items[6].text != `{"skills":[]}` {
				t.Fatalf("ordinary tool did not run with the image: %+v", third.items)
			}
			trailer := testAttachmentMarker("document", "media/outbound/report.txt", "")
			third.reply <- tickerTestResponse{text: answer + "\n\n" + trailer}
			waitTicker(t, ctx, done)
			if !slices.Equal(deliveries, []string{"text", "attachment blocked"}) {
				t.Fatalf("unexpected visual delivery: %v", deliveries)
			}
			if pending, err := store.HasPendingTickerEvents(ctx, key); pending || err != nil {
				t.Fatalf("timer should have been claimed: %t, %v", pending, err)
			}
			if threads, err := store.PendingShellCompletionTopics(ctx, key.ChatID, 2); len(threads) != 0 || err != nil {
				t.Fatalf("shell completion should have been claimed: %v, %v", threads, err)
			}
			_, turns := loadContextTestTurns(t, store, key)
			if len(turns) != 1 || turns[0].Assistant != answer || (!strings.Contains(turns[0].User, "\n\n"+caption+"\n\n") || !strings.HasSuffix(turns[0].User, "\n\n"+followUp)) || strings.Contains(turns[0].User, "data:image") {
				t.Fatal("expected reference-only history and a filtered final reply")
			}
			id := fmt.Sprintf("%x.png", sha1.Sum([]byte(pngData)))
			record, err := store.ImageRecord(ctx, id)
			if err != nil || record.UseCount != 1 || !strings.HasPrefix(turns[0].User, "image://"+id) {
				t.Fatalf("one successful read must be reused across model continuations: %+v, %v", record, err)
			}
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
			history := openContextTestStore(t)
			images := vision.NewStore(t.TempDir(), history)
			id, err := images.Put(ctx, strings.NewReader(pngData))
			if err != nil {
				t.Fatal(err)
			}
			sess := conversation.New(referenceHistoryModel{provider}, history, tickerTestKey)
			ctx = conversation.WithImageStore(ctx, images)
			result := make(chan error, 1)
			go func() { _, err := sess.ReplyWithImageID(ctx, caption, id, images); result <- err }()
			req := waitTicker(t, ctx, requests)
			if !slices.Equal(req.items, []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}}) {
				t.Fatalf("first: %+v", req.items)
			}
			req.reply <- tickerTestResponse{text: "first reply"}
			if err := waitTicker(t, ctx, result); err != nil {
				t.Fatal(err)
			}

			literal := "image://" + id + "\n\n" + next
			go func() { _, err := sess.Reply(ctx, literal); result <- err }()
			req = waitTicker(t, ctx, requests)
			want := []tickerTestItem{{kind: "user", text: caption}, {kind: "image"}, {kind: "assistant", text: "first reply"}, {kind: "user", text: literal}}
			if !slices.Equal(req.items, want) {
				t.Fatalf("active history: got %+v, want %+v", req.items, want)
			}
			req.reply <- tickerTestResponse{text: "second reply"}
			if err := waitTicker(t, ctx, result); err != nil {
				t.Fatal(err)
			}
			before, turns := loadContextTestTurns(t, history, tickerTestKey)
			if len(turns) != 2 || !turns[0].HasInitialImage || turns[1].HasInitialImage {
				t.Fatalf("typed attachment history: %+v", turns)
			}
			if _, err := sess.Compact(ctx); !errors.Is(err, conversation.ErrImageSummaryUnavailable) {
				t.Fatalf("compaction must not silently skip images: %v", err)
			}
			after, _ := loadContextTestTurns(t, history, tickerTestKey)
			if after != before {
				t.Fatal("failed compaction changed history")
			}
			if err := sess.Reset(ctx); err != nil {
				t.Fatal(err)
			}
			go func() { _, err := sess.Reply(ctx, "After reset"); result <- err }()
			req = waitTicker(t, ctx, requests)
			if !slices.Equal(req.items, []tickerTestItem{{kind: "user", text: "After reset"}}) {
				t.Fatalf("reset replayed an old attachment: %+v", req.items)
			}
			req.reply <- tickerTestResponse{text: "third reply"}
			if err := waitTicker(t, ctx, result); err != nil {
				t.Fatal(err)
			}
			record, err := images.Metadata(ctx, id)
			if err != nil || record.UseCount != 2 {
				t.Fatalf("successful ID reads: %+v, %v", record, err)
			}
		})
	}
}

func TestGetImageToolRoundTrip(t *testing.T) {
	_, pngData := testAttachmentPhotos(t)
	for _, backend := range []string{"openai", "codex"} {
		for _, mode := range []string{"found", "missing", "invalid"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				ctx, requests, provider := tickerTestProviderWithPrompt(t, backend, "test prompt")
				history := openContextTestStore(t)
				images := vision.NewStore(t.TempDir(), history)
				id, err := images.Put(ctx, strings.NewReader(pngData))
				if err != nil {
					t.Fatal(err)
				}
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
					activity = append(activity, toolActivityLine(name, detail))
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

				wantOutput := fmt.Sprintf(`{"image_id":%q,"image_ref":%q}`, id, "image://"+id)
				var wantCount int64
				if wantErr == nil {
					second := waitTicker(t, ctx, requests)
					want := []tickerTestItem{
						{kind: "user", text: question},
						{kind: "call", id: callID, text: "get_image"},
						{kind: "result", id: callID, text: wantOutput},
						{kind: "user", text: "Image retrieved by get_image: image://" + id},
						{kind: "image"},
					}
					if !slices.Equal(second.items, want) {
						t.Fatalf("wrong tool result or image placement: %+v", second.items)
					}
					second.reply <- tickerTestResponse{text: "Synthetic photo description"}
					wantCount = 1
				}
				select {
				case extra := <-requests:
					extra.reply <- tickerTestResponse{fail: true}
					t.Fatal("unexpected model request")
				case err := <-done:
					if !errors.Is(err, wantErr) {
						t.Fatalf("tool turn error = %v, want %v", err, wantErr)
					}
				case <-ctx.Done():
					t.Fatal("tool turn did not finish")
				}
				wantActivity := []string{"🖼 查看 " + requested}
				if mode == "invalid" {
					wantActivity = nil
				}
				if !slices.Equal(activity, wantActivity) {
					t.Fatalf("wrong progress: %v", activity)
				}
				rec, err := images.Metadata(ctx, id)
				if err != nil || rec.UseCount != wantCount {
					t.Fatalf("image read count = %d, want %d: %v", rec.UseCount, wantCount, err)
				}
				_, turns := loadContextTestTurns(t, history, tickerTestKey)
				if len(turns) != 1 || turns[0].HasInitialImage || len(turns[0].ToolRounds) != 1 ||
					len(turns[0].ToolRounds[0].Calls) != 1 {
					t.Fatal("tool execution was not persisted as a tool round")
				}
				call := turns[0].ToolRounds[0].Calls[0]
				if call.Name != "get_image" || call.Result == nil {
					t.Fatal("missing persisted tool result")
				}
				if wantErr != nil {
					wantOutput = fmt.Sprintf(`{"error":%q}`, wantErr.Error())
				}
				if *call.Result != wantOutput {
					t.Fatal("persisted tool result contained unexpected data")
				}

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
						if item.kind == "image" {
							t.Fatal("failed tool call or literal reference replayed an image")
						}
					}
				}
				next.reply <- tickerTestResponse{text: "Synthetic follow-up"}
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
				rec, err = images.Metadata(ctx, id)
				if err != nil || rec.UseCount != wantCount || !slices.Equal(activity, wantActivity) {
					t.Fatalf("history replay reran a tool or read the same image twice: %d reads, %v", rec.UseCount, err)
				}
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
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
				go func() { _, err := sess.Reply(ctx, literal); done <- err }()
				after := waitTicker(t, ctx, requests)
				if len(after.items) != 2 || after.items[0].kind != "assistant" || !strings.Contains(after.items[0].text, literal) ||
					after.items[1] != (tickerTestItem{kind: "user", text: literal}) {
					t.Fatalf("compacted references rehydrated: %+v", after.items)
				}
				after.reply <- tickerTestResponse{text: "Done"}
				if err := waitTicker(t, ctx, done); err != nil {
					t.Fatal(err)
				}
				rec, err = images.Metadata(ctx, id)
				if err != nil || rec.UseCount != wantCount+1 {
					t.Fatalf("compaction or later reply read an unexpected number of images: %d, %v", rec.UseCount, err)
				}
			})
		}
	}
}
