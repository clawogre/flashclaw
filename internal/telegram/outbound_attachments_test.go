package telegram

import (
	"bytes"
	"encoding/json"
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
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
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
	files := []outboundAttachment{{"photo", "media/outbound/one.jpg", caption}, {"photo", "media/outbound/two.png", ""}}
	k := conversation.Key{ChatID: -1001234, ThreadID: 42}
	for _, tc := range []struct {
		name, body string
		status     int
		fallback   bool
		uncertain  bool
	}{
		{name: "success", status: 200, body: richOK},
		{name: "explicit rejection", status: 400, body: rejected, fallback: true},
		{name: "unsupported method", status: 404, body: unavailable, fallback: true},
		{name: "generic not found", status: 404, body: `{"ok":false,"error_code":404,"description":"Not Found"}`, uncertain: true},
		{name: "rate limit", status: 429, body: `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`, uncertain: true},
		{name: "bad HTTP status with bad request body", status: 500, body: rejected, uncertain: true},
		{name: "successful HTTP status with bad request body", status: 200, body: rejected, uncertain: true},
		{name: "no explicit ok", status: 400, body: `{"error_code":400,"description":"Bad Request"}`, uncertain: true},
		{name: "conflicting ok", status: 400, body: `{"ok":true,"ok":false,"error_code":400,"description":"Bad Request"}`, uncertain: true},
		{name: "rejection with result", status: 400, body: `{"ok":false,"error_code":400,"description":"Bad Request","result":{"message_id":42}}`, uncertain: true},
		{name: "success with no message", status: 200, body: `{"ok":true,"result":{}}`, uncertain: true},
		{name: "successful text without confirmed photos", status: 200, body: valid, uncertain: true},
		{name: "success with wrong topic", status: 200, body: `{"ok":true,"result":{"message_id":50,"message_thread_id":987}}`, uncertain: true},
		{name: "malformed", status: 400, body: "<html>private transport contents</html>", uncertain: true},
		{name: "oversized", status: 200, body: strings.Repeat(" ", maxMediaAPIResponse+1), uncertain: true},
		{name: "connection interrupted", uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var methods []string
			photos := 0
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
					for i, entry := range rich.Media {
						wantMarkdown += "\n\n![Photo](tg://photo?id=" + entry.ID + ")"
						part, ok := strings.CutPrefix(entry.Media.Media, "attach://")
						if !ok || entry.ID == "" || part != entry.ID+[]string{".jpg", ".png"}[i] ||
							entry.Media.Type != "photo" || entry.Media.Caption != files[i].caption || entry.Media.ParseMode != "" {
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
						return nil, io.ErrUnexpectedEOF
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				case "sendMessage":
					want := prose
					if tc.uncertain {
						want = attachmentUnconfirmedNotice
					}
					if r.FormValue("text") != want || len(r.MultipartForm.File) != 0 {
						t.Errorf("unexpected plain message: %v", r.Form)
					}
					_, _ = io.WriteString(w, valid)
				case "sendPhoto":
					want := []attachmentTestFile{{"one.jpg", testJPEG}, {"two.png", testPNG}}
					if photos >= len(want) {
						t.Fatal("resent a photo")
					}
					if got := testMultipartFile(t, r, "photo"); got != want[photos] || r.FormValue("caption") != files[photos].caption {
						t.Errorf("photo %d = %+v, caption = %q", photos, got, r.FormValue("caption"))
					}
					photos++
					_, _ = io.WriteString(w, valid)
				default:
					t.Fatalf("unexpected Bot API method %s", method)
				}
				return w.Result(), nil
			})
			ok := deliverTurn(t.Context(), b, k, "answer", finalReply{text: prose, media: media, attachments: files}, nil, "", zap.NewNop())
			want := []string{"sendRichMessage"}
			if tc.fallback {
				want = append(want, "sendMessage", "sendPhoto", "sendPhoto")
			} else if tc.uncertain {
				want = append(want, "sendMessage")
			}
			if !slices.Equal(methods, want) || ok == tc.uncertain {
				t.Fatalf("delivery outcome = %t, methods = %v, want %v", ok, methods, want)
			}
		})
	}
}

func TestGroupPhotoFallbackReportsPacedAttachments(t *testing.T) {
	const prose = "Here are the three requested photos."
	jpg, _ := testAttachmentPhotos(t)
	media := attachmentTestWorkspace(t, map[string]string{"one.jpg": jpg, "two.jpg": jpg, "three.jpg": jpg})
	files := []outboundAttachment{
		{kind: "photo", path: "media/outbound/one.jpg"},
		{kind: "photo", path: "media/outbound/two.jpg"},
		{kind: "photo", path: "media/outbound/three.jpg"},
	}
	key := conversation.Key{ChatID: -1001234, ThreadID: 42}
	for _, tc := range []struct {
		name        string
		exhausted   bool
		richSuccess bool
		unconfirmed bool
		cooldown    bool
	}{
		{name: "exhausted progress with rejection", exhausted: true},
		{name: "unconfirmed photo is not replayed", exhausted: true, unconfirmed: true},
		{name: "new cooldown blocks planned photos and notice", exhausted: true, cooldown: true},
		{name: "available budget with rejection"},
		{name: "exhausted progress with rich success", exhausted: true, richSuccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := withMessagePacer(t.Context(), true)
				if tc.exhausted {
					for range groupProgressQuota {
						if err := paceTelegramMessage(ctx, true); err != nil {
							t.Fatal(err)
						}
					}
				}
				var methods, texts, photos []string
				b := attachmentTestBot(t, func(method string, r *http.Request) (*http.Response, error) {
					methods = append(methods, method)
					checkAttachmentTopic(t, method, r, key)
					w := httptest.NewRecorder()
					switch method {
					case "sendRichMessage":
						if tc.richSuccess {
							_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":50,"rich_message":{"blocks":[`+strings.TrimSuffix(strings.Repeat(`{"type":"photo","photo":[{"file_id":"photo"}]},`, 3), ",")+`]}}}`)
						} else {
							w.WriteHeader(http.StatusNotFound)
							_, _ = io.WriteString(w, `{"ok":false,"error_code":404,"description":"Not Found: unknown method"}`)
						}
						return w.Result(), nil
					case "sendMessage":
						texts = append(texts, r.FormValue("text"))
						if tc.cooldown {
							// Simulate another topic learning a cooldown after the text was admitted.
							noteTelegramThrottle(ctx, &bot.TooManyRequestsError{RetryAfter: 60})
						}
					case "sendPhoto":
						photos = append(photos, testMultipartFile(t, r, "photo").name)
						if tc.unconfirmed {
							return nil, io.ErrUnexpectedEOF
						}
					default:
						t.Fatalf("unexpected Bot API call %s", method)
					}
					_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":51}}`)
					return w.Result(), nil
				})
				ok := deliverTurn(ctx, b, key, "answer", finalReply{text: prose, media: media, attachments: files}, nil, "", zap.NewNop())
				switch {
				case tc.richSuccess:
					if !ok || !slices.Equal(methods, []string{"sendRichMessage"}) {
						t.Fatalf("rich outcome = %t, calls = %v", ok, methods)
					}
				case tc.unconfirmed:
					if ok || !slices.Equal(methods, []string{"sendRichMessage", "sendMessage", "sendPhoto", "sendMessage"}) ||
						!slices.Equal(photos, []string{"one.jpg"}) || len(texts) != 2 || texts[1] != attachmentUnconfirmedNotice {
						t.Fatalf("uncertain fallback: outcome = %t, calls = %v, texts = %q, photos = %v", ok, methods, texts, photos)
					}
				case tc.cooldown:
					if ok || !slices.Equal(methods, []string{"sendRichMessage", "sendMessage"}) || len(photos) != 0 || len(texts) != 1 ||
						!strings.Contains(texts[0], "第 1 至第 2 张照片将另行尝试发送，以实际收到为准") ||
						!strings.Contains(texts[0], "第 3 张照片未发送") {
						t.Fatalf("cooldown fallback: outcome = %t, calls = %v, texts = %q, photos = %v", ok, methods, texts, photos)
					}
				case !tc.exhausted:
					if !ok || !slices.Equal(methods, []string{"sendRichMessage", "sendMessage", "sendPhoto", "sendPhoto", "sendPhoto"}) ||
						!slices.Equal(texts, []string{prose + "\n\n第 1 至第 3 张照片将另行尝试发送，以实际收到为准。"}) || !slices.Equal(photos, []string{"one.jpg", "two.jpg", "three.jpg"}) {
						t.Fatalf("unpaced fallback: outcome = %t, calls = %v, texts = %q, photos = %v", ok, methods, texts, photos)
					}
				default:
					if ok || !slices.Equal(methods, []string{"sendRichMessage", "sendMessage", "sendPhoto", "sendPhoto"}) ||
						!slices.Equal(photos, []string{"one.jpg", "two.jpg"}) || len(texts) != 1 ||
						!strings.HasPrefix(texts[0], prose+"\n\n") || !strings.Contains(texts[0], "第 3 张照片未发送") {
						t.Fatalf("paced fallback: outcome = %t, calls = %v, texts = %q, photos = %v", ok, methods, texts, photos)
					}
				}
			})
		})
	}
}

func TestAppendPhotoBudgetNoticeKeepsTextWithinTelegramLimit(t *testing.T) {
	notice := photoBudgetNotice(2, 3)
	if got := appendPhotoBudgetNotice(" ", notice); got != notice {
		t.Fatalf("attachment-only notice = %q", got)
	}
	suffix := "\n\n" + notice
	room := 4096 - len(utf16.Encode([]rune(suffix)))
	for _, tail := range []string{"x", "🚀"} {
		text := strings.Repeat("a", room-len(utf16.Encode([]rune(tail)))) + tail
		if got := appendPhotoBudgetNotice(text, notice); got != text+suffix {
			t.Fatal("exactly fitting text was cut")
		}
		if got := appendPhotoBudgetNotice(text+"🚀", notice); !strings.HasSuffix(got, "…"+suffix) ||
			len(utf16.Encode([]rune(got))) > 4096 || strings.ContainsRune(got, '\uFFFD') {
			t.Fatal("truncation split a rune, lost the notice or exceeded the limit")
		}
	}
}

func TestFinalDocumentAttachmentDelivery(t *testing.T) {
	const prose = "Here are the requested files."
	const caption = "Weekly <report> *plain*"
	testJPEG, _ := testAttachmentPhotos(t)
	k := conversation.Key{ChatID: -1001234}
	files := []outboundAttachment{
		{"document", "media/outbound/周 报.pdf", caption},
		{"photo", "media/outbound/photo.jpg", ""},
		{"document", "media/outbound/last.txt", ""},
	}
	for _, tc := range []struct {
		name, issue, notice string
		want                []string
	}{
		{name: "mixed files in order", want: []string{"sendRichMessage", "sendDocument", "sendPhoto", "sendDocument"}},
		{name: "path replaced after validation", issue: "replace", want: []string{"sendRichMessage", "sendDocument", "sendPhoto", "sendDocument"}},
		{name: "ordinary rich text fallback", issue: "rich", want: []string{"sendRichMessage", "sendMessage", "sendDocument", "sendPhoto", "sendDocument"}},
		{name: "unconfirmed prose", issue: "text", notice: attachmentNotStartedNotice, want: []string{"sendRichMessage", "sendMessage"}},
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
						path := filepath.Join(media.workspace, filepath.FromSlash(files[0].path))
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
					if r.FormValue("text") != want || len(r.MultipartForm.File) != 0 {
						t.Errorf("wrong plain reply: %v", r.Form)
					}
				case "sendPhoto", "sendDocument":
					want := []attachmentTestFile{{"周 报.pdf", "test-document"}, {"photo.jpg", testJPEG}, {"last.txt", "third"}}
					if uploads >= len(want) {
						t.Fatal("resent an attachment")
					}
					if got := testMultipartFile(t, r, files[uploads].kind); got != want[uploads] || r.FormValue("caption") != files[uploads].caption {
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
	large("full-1", maxFile)
	large("full-2", maxFile)
	large("extra", 1)
	fixtures := []struct{ name, kind, path string }{
		{"URL", "document", "https://example.invalid/file"},
		{"absolute traversal", "document", filepath.ToSlash(out) + "/../outbound/ok.txt"},
		{"directory", "document", filepath.ToSlash(out)},
		{"traversal", "document", "media/outbound/../outbound/ok.txt"},
		{"inbound", "document", "media/inbound/ok.txt"},
		{"missing", "document", "media/outbound/missing.txt"},
		{"empty", "document", "media/outbound/empty"},
		{"oversized", "document", "media/outbound/oversized"},
		{"wrong photo type", "photo", "media/outbound/not-photo.png"},
		{"mismatched photo extension", "photo", "media/outbound/mismatch.jpg"},
		{"missing photo extension", "photo", "media/outbound/no-ext"},
	}
	if err := os.Symlink(filepath.Join(out, "ok.txt"), filepath.Join(out, "symlink")); err == nil {
		fixtures = append(fixtures, struct{ name, kind, path string }{"symlink", "document", "media/outbound/symlink"})
	}
	require.NoError(t, os.WriteFile(filepath.Join(out, "linked"), []byte("example"), 0o600))
	if err := os.Link(filepath.Join(out, "linked"), filepath.Join(out, "hardlink")); err == nil {
		fixtures = append(fixtures, struct{ name, kind, path string }{"hardlink", "document", "media/outbound/hardlink"})
	}
	k := conversation.Key{ChatID: 100, ThreadID: 42}
	reject := func(t *testing.T, files []outboundAttachment) {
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
			reject(t, []outboundAttachment{{"document", "media/outbound/ok.txt", ""}, {tc.kind, tc.path, ""}})
		})
	}
	t.Run("same file by relative and absolute paths", func(t *testing.T) {
		reject(t, []outboundAttachment{
			{"document", "media/outbound/ok.txt", ""},
			{"document", filepath.ToSlash(filepath.Join(out, "ok.txt")), ""},
		})
	})
	t.Run("aggregate", func(t *testing.T) {
		files := []outboundAttachment{{"document", "media/outbound/full-1", ""}, {"document", "media/outbound/full-2", ""}}
		if loaded, err := media.readOutboundAttachments(t.Context(), files); len(loaded) != 2 || err != nil {
			t.Fatalf("exact byte limit: loaded %d files, %v", len(loaded), err)
		}
		reject(t, append(files, outboundAttachment{"document", "media/outbound/extra", ""}))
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
			if r.Context().Err() != nil || r.FormValue("text") != attachmentUnconfirmedNotice {
				t.Errorf("notice context = %v, form = %v", r.Context().Err(), r.Form)
			}
			w := httptest.NewRecorder()
			telegramOK(w, models.Message{ID: 50})
			return w.Result(), nil
		})
		ok := deliverTurn(t.Context(), b, k, "answer", finalReply{
			text: "Here is the photo.", media: media, attachments: []outboundAttachment{{"photo", "media/outbound/photo.jpg", ""}},
		}, nil, "", zap.NewNop())
		if ok || !slices.Equal(calls, []string{"sendRichMessage", "sendMessage"}) {
			t.Fatalf("delivery outcome = %t, calls = %v", ok, calls)
		}
	})
}
