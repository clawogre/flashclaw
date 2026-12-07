package telegram

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single/storetest"
	"flashclaw/internal/vision"
)

func TestReceiveVisualPhotoAdmitsOnlyCompleteImages(t *testing.T) {
	var b bytes.Buffer
	require.NoError(t, png.Encode(&b, image.NewNRGBA(image.Rect(0, 0, 16, 16))))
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
		{name: "oversized Telegram update", updateSize: maxDownloadBytes + 1, want: vision.ErrSourceSafetyLimit},
		{name: "oversized GetFile size", fileSize: maxDownloadBytes + 1, want: vision.ErrSourceSafetyLimit, calls: 1},
		{name: "oversized Content-Length", length: maxDownloadBytes + 1, want: vision.ErrSourceSafetyLimit, calls: 2},
		{name: "oversized stream without sizes", body: strings.Repeat("z", maxDownloadBytes+1), want: vision.ErrSourceSafetyLimit, calls: 2},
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
			require.NoError(t, err)
			work, data := t.TempDir(), t.TempDir()
			m := newMediaTransport(work, client)
			m.dataDir = data
			_, channels := storetest.Open(t, data)
			lane := bindTestTopic(t, channels, 42, conversation.Key{ChatID: 42})
			m.images = lane.Images
			kind := tc.kind
			if kind == "" {
				kind = "photo"
			}
			id, err := m.receiveVisualPhoto(t.Context(), b, &attachment{kind: kind, id: "fixture", size: tc.updateSize})
			if !errors.Is(err, tc.want) || (id != "") != (tc.want == nil) || calls != tc.calls || len(m.slots) != 0 {
				t.Fatalf("id=%q error=%v calls=%d slots=%d", id, err, calls, len(m.slots))
			}
			for _, root := range []string{work, data} {
				if _, err := os.Stat(filepath.Join(root, "media")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("visual photo receive wrote to attachment storage")
				}
			}
			wantID := fmt.Sprintf("%x.png", sha1.Sum([]byte(pngData)))
			if tc.want != nil {
				if _, err := os.Stat(filepath.Join(lane.Media.Name(), "image")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("failed download or validation published a file")
				}
				if err := lane.Images.CheckStored(t.Context(), wantID); !errors.Is(err, vision.ErrImageNotFound) {
					t.Fatalf("failed download or validation registered an image: %v", err)
				}
				return
			}
			require.Equal(t, wantID, id, "id=%q want %q", id, wantID)
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(pngData)))
			body, err := os.ReadFile(filepath.Join(lane.Media.Name(), "image", digest[:2], digest+".png"))
			if err != nil || string(body) != pngData {
				t.Fatalf("original download not preserved: %v", err)
			}
			require.NoError(t, lane.Images.CheckStored(t.Context(), id))
		})
	}
}
