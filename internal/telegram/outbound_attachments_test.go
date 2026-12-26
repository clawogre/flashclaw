package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"flashclaw/internal/artifact"
	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
)

func testAttachmentPhotos(t *testing.T) (string, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var jpg, pngData bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpg, img, nil))
	require.NoError(t, png.Encode(&pngData, img))
	return jpg.String(), pngData.String()
}

type attachmentTestFile struct{ name, content string }

func attachmentTestBot(t *testing.T, handle func(string, *http.Request) (*http.Response, error)) *bot.Bot {
	t.Helper()
	const token = "100:final-attachments"
	const api = "https://bot-api.invalid"
	client := &http.Client{Transport: finalReplyTransport(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		method, ok := strings.CutPrefix(r.URL.String(), api+"/bot"+token+"/")
		if !ok || r.Method != http.MethodPost {
			t.Errorf("unexpected attachment test request %s %s", r.Method, r.URL)
			return nil, io.ErrUnexpectedEOF
		}
		if err := r.ParseMultipartForm(256 << 10); err != nil {
			t.Errorf("parse %s: %v", method, err)
			return nil, err
		}
		defer r.MultipartForm.RemoveAll()
		if len(r.MultipartForm.File) != 0 && r.GetBody != nil {
			t.Errorf("%s upload is rewindable", method)
		}
		return handle(method, r)
	})}
	b, err := bot.New(token, bot.WithSkipGetMe(), bot.WithServerURL(api), bot.WithHTTPClient(time.Second, mediaAPIClient{client}))
	require.NoError(t, err)
	return b
}

func attachmentTestWorkspace(t *testing.T, files map[string]string) *mediaTransport {
	t.Helper()
	ws, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	out := filepath.Join(ws, "media", "outbound")
	require.NoError(t, os.MkdirAll(out, 0o700))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(out, name), []byte(content), 0o600))
	}
	return newMediaTransport(ws, nil)
}

func testMultipartFile(t *testing.T, r *http.Request, field string) attachmentTestFile {
	t.Helper()
	f, hdr, err := r.FormFile(field)
	require.NoError(t, err, "multipart field %q: %v", field, err)
	defer f.Close()
	data, err := io.ReadAll(f)
	require.NoError(t, err)
	return attachmentTestFile{hdr.Filename, string(data)}
}

func checkAttachmentTopic(t *testing.T, method string, r *http.Request, k conversation.Key) {
	t.Helper()
	thread := ""
	if k.ThreadID != 0 {
		thread = strconv.Itoa(k.ThreadID)
	}
	if r.FormValue("chat_id") != strconv.FormatInt(k.ChatID, 10) || r.FormValue("message_thread_id") != thread ||
		r.Form.Has("parse_mode") || r.Form.Has("reply_parameters") || (thread == "" && r.Form.Has("message_thread_id")) {
		t.Errorf("incorrect %s scope or format: %v", method, r.Form)
	}
}

func TestFinalPhotoAttachmentDelivery(t *testing.T) {
	const prose = "**Here are the requested photos.**"
	const caption = "Weekly <report> *plain*"
	const valid = `{"ok":true,"result":{"message_id":50}}`
	const rejected = `{"ok":false,"error_code":400,"description":"Bad Request: invalid rich input"}`
	const unavailable = `{"ok":false,"error_code":404,"description":"Not Found: unknown method"}`
	const richOK = `{"ok":true,"result":{"message_id":50,"rich_message":{"blocks":[{"type":"photo","photo":[{"file_id":"one"}]},{"type":"photo","photo":[{"file_id":"two"}]}]}}}`
	testJPEG, testPNG := testAttachmentPhotos(t)
	media := attachmentTestWorkspace(t, map[string]string{"one.jpg": testJPEG, "two.png": testPNG})
	files := []artifact.Directive{{Kind: "photo", Path: "media/outbound/one.jpg", Caption: caption}, {Kind: "photo", Path: "media/outbound/two.png"}}
	k := conversation.Key{ChatID: -1001234, ThreadID: 42}
	for _, tc := range []struct {
		name, body string
		status     int
		outcome    string
		photoOnly  bool
	}{
		{name: "success", status: 200, body: richOK},
		{name: "explicit rejection", status: 400, body: rejected, outcome: "rejected"},
		{name: "unsupported method", status: 404, body: unavailable, outcome: "rejected"},
		{name: "generic not found", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found"}`, outcome: "rejected"},
		{name: "rate limit", status: 429, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":60}}`, outcome: "rejected"},
		{name: "bad HTTP status with bad request body", status: 500, body: rejected, outcome: "unconfirmed"},
		{name: "successful HTTP status with bad request body", status: 200, body: rejected, outcome: "unconfirmed"},
		{name: "no explicit ok", status: 400, body: `{"error_code":400,"description":"Bad Request"}`, outcome: "unconfirmed"},
		{name: "conflicting ok", status: 400, body: `{"ok":true,"ok":false,"error_code":400,"description":"Bad Request"}`, outcome: "unconfirmed"},
		{name: "rejection with result", status: 400, body: `{"ok":false,"error_code":400,"description":"Bad Request","result":{"message_id":42}}`, outcome: "unconfirmed"},
		{name: "success with no message", status: 200, body: `{"ok":true,"result":{}}`, outcome: "unconfirmed"},
		{name: "successful text without confirmed photos", status: 200, body: valid, outcome: "unconfirmed", photoOnly: true},
		{name: "success with wrong topic", status: 200, body: `{"ok":true,"result":{"message_id":50,"message_thread_id":987}}`, outcome: "unconfirmed"},
		{name: "malformed", status: 400, body: "<html>private transport contents</html>", outcome: "unconfirmed"},
		{name: "oversized", status: 200, body: strings.Repeat(" ", maxMediaAPIResponse+1), outcome: "unconfirmed"},
		{name: "request timed out", outcome: "unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var methods []string
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				methods = append(methods, method)
				checkAttachmentTopic(t, method, r, k)
				w := httptest.NewRecorder()
				switch method {
				case "sendRichMessage":
					var rich struct {
						Markdown string
						Media    []struct {
							ID    string
							Media struct {
								Type, Media, Caption string
								ParseMode            string `json:"parse_mode"`
							}
						}
					}
					if err := json.Unmarshal([]byte(r.FormValue("rich_message")), &rich); err != nil || len(rich.Media) != 2 || len(r.MultipartForm.File) != 2 {
						t.Fatalf("bad rich attachment request: %q, %v", r.FormValue("rich_message"), err)
					}
					wantMarkdown := prose
					batch := strings.TrimSuffix(strings.TrimPrefix(rich.Media[0].ID, "attachment-"), "-1")
					for i, entry := range rich.Media {
						if !generatedid.Valid(generatedid.AttachmentBatch, batch) || entry.ID != fmt.Sprintf("attachment-%s-%d", batch, i+1) || len(entry.ID) > 64 {
							t.Errorf("invalid attachment ID %q", entry.ID)
						}
						wantMarkdown += "\n\n![Photo](tg://photo?id=" + entry.ID + ")"
						part, ok := strings.CutPrefix(entry.Media.Media, "attach://")
						if !ok || entry.ID == "" || part != entry.ID+[]string{".jpg", ".png"}[i] ||
							entry.Media.Type != "photo" || entry.Media.Caption != files[i].Caption || entry.Media.ParseMode != "" {
							t.Errorf("wrong rich photo %d: %+v", i, entry)
						}
						if got := testMultipartFile(t, r, part); got != (attachmentTestFile{part, []string{testJPEG, testPNG}[i]}) {
							t.Errorf("wrong rich photo part %d: %+v", i, got)
						}
					}
					if rich.Markdown != wantMarkdown {
						t.Errorf("rich Markdown = %q, want %q", rich.Markdown, wantMarkdown)
					}
					if tc.status == 0 {
						return nil, context.DeadlineExceeded
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				case "sendMessage":
					text := r.FormValue("text")
					switch {
					case tc.photoOnly:
						assert.Equal(t, attachmentUnconfirmedNotice, text)
					case tc.outcome == "rejected":
						assert.Contains(t, text, "Telegram 拒绝发送正文")
						assert.Contains(t, text, photoAttachmentRejectedNotice)
						assert.NotContains(t, text, "附件可能已送达")
					default:
						assert.Contains(t, text, "Telegram 未确认正文送达")
						assert.Contains(t, text, attachmentUnconfirmedNotice)
					}
					assert.NotContains(t, text, prose)
					_, _ = io.WriteString(w, valid)
				default:
					t.Fatalf("unexpected Bot API method %s", method)
				}
				return w.Result(), nil
			})
			core, logs := observer.New(zap.DebugLevel)
			logger := zap.New(core)
			ctx := servicelog.WithLogger(t.Context(), logger)
			ok := deliverTurn(ctx, b, k, "answer", finalReply{text: prose, media: media, attachments: files}, nil, "", logger)
			want := []string{"sendRichMessage"}
			outcome := tc.outcome
			if outcome == "" {
				outcome = "acknowledged"
			} else {
				want = append(want, "sendMessage")
			}
			assert.Equal(t, want, methods)
			assert.Equal(t, tc.outcome == "", ok)
			assert.Equal(t, 1, logs.FilterMessage("Telegram attachment batch").FilterField(zap.String("stage", "rich_photo_upload")).FilterField(zap.String("outcome", outcome)).Len())
		})
	}
}

func TestRichPhotoAttachmentNotAttempted(t *testing.T) {
	jpeg, _ := testAttachmentPhotos(t)
	media := attachmentTestWorkspace(t, map[string]string{"one.jpg": jpeg})
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)
	ctx := servicelog.WithLogger(t.Context(), logger)
	ctx = context.WithValue(ctx, finalReplyAccessKey{}, func(context.Context) bool { return false })
	b := attachmentTestBot(t, func(method string, _ *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request: %s", method)
		return nil, io.ErrUnexpectedEOF
	})
	key := conversation.Key{ChatID: -1001234, ThreadID: 42}
	notice, err := media.sendFinalAttachments(ctx, b, key, "test answer", []artifact.Directive{{Kind: "photo", Path: "media/outbound/one.jpg"}}, logger)
	require.ErrorIs(t, err, errTelegramReplyAccessChanged)
	assert.Equal(t, attachmentNotStartedNotice, notice)
	assert.Equal(t, 1, logs.FilterMessage("Telegram attachment batch").FilterField(zap.String("outcome", "not_attempted")).Len())
}

func TestFinalDocumentAttachmentDelivery(t *testing.T) {
	const prose = "Here are the requested files."
	const caption = "Weekly <report> *plain*"
	testJPEG, _ := testAttachmentPhotos(t)
	k := conversation.Key{ChatID: -1001234}
	files := []artifact.Directive{
		{Kind: "document", Path: "media/outbound/周 报.pdf", Caption: caption},
		{Kind: "photo", Path: "media/outbound/photo.jpg"},
		{Kind: "document", Path: "media/outbound/last.txt"},
	}
	for _, tc := range []struct {
		name, issue, notice string
		want                []string
	}{
		{name: "mixed files in order", want: []string{"sendRichMessage", "sendDocument", "sendPhoto", "sendDocument"}},
		{name: "path replaced after validation", issue: "replace", want: []string{"sendRichMessage", "sendDocument", "sendPhoto", "sendDocument"}},
		{name: "rich text rejection stops uploads", issue: "rich", notice: "FlashClaw 未完成本轮", want: []string{"sendRichMessage", "sendMessage"}},
		{name: "unconfirmed prose", issue: "text", notice: "FlashClaw 未完成本轮", want: []string{"sendRichMessage", "sendMessage"}},
		{name: "unconfirmed photo after document", issue: "photo", notice: attachmentUnconfirmedNotice, want: []string{"sendRichMessage", "sendDocument", "sendPhoto", "sendMessage"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media := attachmentTestWorkspace(t, map[string]string{"周 报.pdf": "test-document", "photo.jpg": testJPEG, "last.txt": "third"})
			var methods []string
			uploads := 0
			b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
				methods = append(methods, method)
				checkAttachmentTopic(t, method, r, k)
				w := httptest.NewRecorder()
				switch method {
				case "sendRichMessage":
					if testRichMarkdown(t, r.FormValue("rich_message")) != prose || len(r.MultipartForm.File) != 0 {
						t.Errorf("wrong final text: %v", r.Form)
					}
					switch tc.issue {
					case "replace":
						path := filepath.Join(media.workspace, filepath.FromSlash(files[0].Path))
						if assert.NoError(t, os.Rename(path, path+".original")) {
							assert.NoError(t, os.WriteFile(path, []byte("replacement"), 0o600))
						}
					case "rich":
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request"}`)
						return w.Result(), nil
					case "text":
						telegramOK(w, models.Message{})
						return w.Result(), nil
					}
				case "sendMessage":
					want := tc.notice
					if want == "" {
						want = prose
					}
					if !strings.Contains(r.FormValue("text"), want) || len(r.MultipartForm.File) != 0 {
						t.Errorf("wrong plain reply: %v", r.Form)
					}
				case "sendPhoto", "sendDocument":
					want := []attachmentTestFile{{"周 报.pdf", "test-document"}, {"photo.jpg", testJPEG}, {"last.txt", "third"}}
					if uploads >= len(want) {
						t.Fatal("resent an attachment")
					}
					if got := testMultipartFile(t, r, files[uploads].Kind); got != want[uploads] || r.FormValue("caption") != files[uploads].Caption {
						t.Errorf("file %d = %+v, caption = %q", uploads, got, r.FormValue("caption"))
					}
					uploads++
					if tc.issue == "photo" && method == "sendPhoto" {
						return nil, io.ErrUnexpectedEOF
					}
				default:
					t.Fatalf("unexpected Bot API method %s", method)
				}
				telegramOK(w, models.Message{ID: len(methods)})
				return w.Result(), nil
			})
			ok := deliverTurn(t.Context(), b, k, "answer", finalReply{text: prose, media: media, attachments: files}, nil, "", zap.NewNop())
			if !slices.Equal(methods, tc.want) || ok != (tc.notice == "") {
				t.Fatalf("delivery outcome = %t, methods = %v, want %v", ok, methods, tc.want)
			}
		})
	}
}

func TestFinalAttachmentValidationBeforeAnyUpload(t *testing.T) {
	_, testPNG := testAttachmentPhotos(t)
	media := attachmentTestWorkspace(t, map[string]string{
		"ok.txt": "safe fixture", "empty": "", "not-photo.png": "plain text", "mismatch.jpg": testPNG, "no-ext": testPNG,
	})
	out := filepath.Join(media.workspace, "media", "outbound")
	large := func(name string, size int64) {
		t.Helper()
		f, err := os.Create(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
	}
	const maxFile = tools.MaxTelegramUploadBytes
	large("oversized", maxFile+1)
	large("full-1", (8<<20)+1)
	large("full-2", (8<<20)+1)
	large("extra", 1)
	large("fourth", 2)
	fixtures := []struct{ name, kind, path string }{
		{"URL", "document", "https://example.invalid/file"},
		{"directory", "document", filepath.ToSlash(out)},
		{"inbound", "document", "media/inbound/ok.txt"},
		{"missing", "document", "media/outbound/missing.txt"},
		{"oversized", "document", "media/outbound/oversized"},
		{"wrong photo type", "photo", "media/outbound/not-photo.png"},
		{"mismatched photo extension", "photo", "media/outbound/mismatch.jpg"},
		{"missing photo extension", "photo", "media/outbound/no-ext"},
	}
	k := conversation.Key{ChatID: 100, ThreadID: 42}
	reject := func(t *testing.T, files []artifact.Directive) {
		t.Helper()
		const prose = "Here is the answer."
		var methods []string
		b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
			methods = append(methods, method)
			checkAttachmentTopic(t, method, r, k)
			assert.Len(t, r.MultipartForm.File, 0, "a partially valid batch uploaded bytes")
			switch method {
			case "sendRichMessage":
				if testRichMarkdown(t, r.FormValue("rich_message")) != prose {
					t.Errorf("final text changed: %v", r.Form)
				}
			case "sendMessage":
				if r.FormValue("text") != attachmentValidationNotice {
					t.Errorf("unsafe or missing diagnostic: %v", r.Form)
				}
			}
			w := httptest.NewRecorder()
			telegramOK(w, models.Message{ID: 50})
			return w.Result(), nil
		})
		if ok := deliverTurn(t.Context(), b, k, "answer", finalReply{text: prose, media: media, attachments: files}, nil, "", zap.NewNop()); ok ||
			!slices.Equal(methods, []string{"sendRichMessage", "sendMessage"}) {
			t.Fatalf("rejected delivery outcome = %t, methods = %v", ok, methods)
		}
	}
	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			reject(t, []artifact.Directive{{Kind: "document", Path: "media/outbound/ok.txt"}, {Kind: tc.kind, Path: tc.path}})
		})
	}
	t.Run("same file by relative and absolute paths", func(t *testing.T) {
		reject(t, []artifact.Directive{
			{Kind: "document", Path: "media/outbound/ok.txt"},
			{Kind: "document", Path: filepath.ToSlash(filepath.Join(out, "ok.txt"))},
		})
	})
	t.Run("same file by hard link", func(t *testing.T) {
		if err := os.Link(filepath.Join(out, "ok.txt"), filepath.Join(out, "other.txt")); err != nil {
			t.Skip(err)
		}
		reject(t, []artifact.Directive{{Kind: "document", Path: "media/outbound/ok.txt"}, {Kind: "document", Path: "media/outbound/other.txt"}})
	})
	t.Run("above old count and byte limits", func(t *testing.T) {
		files := []artifact.Directive{{Kind: "document", Path: "media/outbound/full-1"}, {Kind: "document", Path: "media/outbound/full-2"},
			{Kind: "document", Path: "media/outbound/extra"}, {Kind: "document", Path: "media/outbound/fourth"}}
		k := conversation.Key{ChatID: 100, ThreadID: 42}
		var uploaded []int64
		b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
			checkAttachmentTopic(t, method, r, k)
			w := httptest.NewRecorder()
			msg := models.Message{ID: 50}
			if method == "sendDocument" {
				if headers := r.MultipartForm.File["document"]; assert.Len(t, headers, 1) {
					uploaded = append(uploaded, headers[0].Size)
				}
				msg.Document = &models.Document{FileID: "fixture"}
			}
			telegramOK(w, msg)
			return w.Result(), nil
		})
		assert.True(t, deliverTurn(t.Context(), b, k, "answer", finalReply{text: "fixture", media: media, attachments: files}, nil, "", zap.NewNop()))
		assert.Equal(t, []int64{(8 << 20) + 1, (8 << 20) + 1, 1, 2}, uploaded)
	})
}

func TestFinalAttachmentTimeoutStillReportsUncertainty(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testJPEG, _ := testAttachmentPhotos(t)
		media := attachmentTestWorkspace(t, map[string]string{"photo.jpg": testJPEG})
		k := conversation.Key{ChatID: 1, ThreadID: 42}
		var calls []string
		b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
			calls = append(calls, method)
			if method == "sendRichMessage" {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			if r.Context().Err() != nil || !strings.Contains(r.FormValue("text"), "Telegram 未确认正文送达") {
				t.Errorf("notice context = %v, form = %v", r.Context().Err(), r.Form)
			}
			w := httptest.NewRecorder()
			telegramOK(w, models.Message{ID: 50})
			return w.Result(), nil
		})
		ok := deliverTurn(t.Context(), b, k, "answer", finalReply{
			text: "Here is the photo.", media: media, attachments: []artifact.Directive{{Kind: "photo", Path: "media/outbound/photo.jpg"}},
		}, nil, "", zap.NewNop())
		if ok || !slices.Equal(calls, []string{"sendRichMessage", "sendMessage"}) {
			t.Fatalf("delivery outcome = %t, calls = %v", ok, calls)
		}
	})
}

func TestOutboundPathSpellingSelectsDataDirectory(t *testing.T) {
	ws, data := t.TempDir(), t.TempDir()
	for _, item := range []struct{ root, body string }{{ws, "workspace version"}, {data, "data version"}} {
		dir := filepath.Join(item.root, "media", "outbound")
		require.NoError(t, os.MkdirAll(dir, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "report.txt"), []byte(item.body), 0600))
	}
	m := newMediaTransport(ws, nil)
	m.dataDir = data
	for _, name := range []string{"media/outbound/report.txt", "./media/outbound/report.txt", ".//media/./outbound//report.txt"} {
		files, err := m.readOutboundAttachments(t.Context(), t.TempDir(), []artifact.Directive{{Kind: "document", Path: name}})
		require.NoError(t, err, name)
		require.Len(t, files, 1)
		got, err := os.ReadFile(files[0].snapshot)
		require.NoError(t, err)
		require.Equal(t, "data version", string(got), name)
	}
}
