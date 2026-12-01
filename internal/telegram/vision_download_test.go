package telegram

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

func TestReceiveVisualPhotoValidatesWithoutStaging(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	pngData := b.String()
	for _, tc := range []struct {
		name       string
		kind       string
		body       string
		updateSize int64
		fileSize   int64
		length     int64
		redirect   bool
		want       error
		calls      int
	}{
		{name: "valid photo", body: pngData, fileSize: int64(len(pngData)), calls: 2},
		{name: "document is not a photo", kind: "document", want: vision.ErrInvalidImage},
		{name: "download is not an image", body: "not an image", want: vision.ErrInvalidImage, calls: 2},
		{name: "oversized Telegram update", updateSize: vision.MaxSourceBytes + 1, want: vision.ErrImageLimit},
		{name: "oversized GetFile size", fileSize: vision.MaxSourceBytes + 1, want: vision.ErrImageLimit, calls: 1},
		{name: "oversized Content-Length", length: vision.MaxSourceBytes + 1, want: vision.ErrImageLimit, calls: 2},
		{name: "oversized stream without sizes", body: strings.Repeat("z", vision.MaxSourceBytes+1), want: vision.ErrImageLimit, calls: 2},
		{name: "short stream with a complete PNG", body: pngData, fileSize: int64(len(pngData)) + 1, want: errReceiveMedia, calls: 2},
		{name: "download redirect is not followed", redirect: true, want: errReceiveMedia, calls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: finalReplyTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Body != nil {
					defer req.Body.Close()
				}
				w := httptest.NewRecorder()
				if req.URL.Host != "bot-api.invalid" {
					t.Fatal("Telegram download was redirected to another origin")
				}
				switch req.Method + " " + req.URL.Path {
				case "POST /bot100:vision/getFile":
					telegramOK(w, models.File{FilePath: "photos/current.png", FileSize: tc.fileSize})
				case "GET /file/bot100:vision/photos/current.png":
					if req.Header.Get("Accept-Encoding") != "identity" {
						t.Fatal("download did not request identity encoding")
					}
					if tc.redirect {
						w.Header().Set("Location", "https://other.invalid/fixture")
						w.WriteHeader(http.StatusFound)
					}
					resp := w.Result()
					resp.Body = io.NopCloser(strings.NewReader(tc.body))
					resp.ContentLength = -1
					if tc.length != 0 {
						resp.ContentLength = tc.length
					}
					return resp, nil
				default:
					t.Fatal("unexpected Telegram API request")
				}
				return w.Result(), nil
			})}
			b, err := bot.New("100:vision", bot.WithSkipGetMe(), bot.WithServerURL("https://bot-api.invalid"), bot.WithHTTPClient(time.Second, mediaAPIClient{client}))
			if err != nil {
				t.Fatal(err)
			}
			work, data := t.TempDir(), t.TempDir()
			m := newMediaTransport(work, client)
			m.dataDir = data
			kind := tc.kind
			if kind == "" {
				kind = "photo"
			}
			img, err := m.receiveVisualPhoto(t.Context(), b, &attachment{kind: kind, id: "fixture", size: tc.updateSize})
			if !errors.Is(err, tc.want) || img.Valid() != (tc.want == nil) || calls != tc.calls || len(m.slots) != 0 {
				t.Fatalf("valid=%t error=%v calls=%d slots=%d", img.Valid(), err, calls, len(m.slots))
			}
			for _, root := range []string{work, data} {
				if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
					t.Fatal("visual photo receive wrote to attachment storage")
				}
			}
		})
	}
}
