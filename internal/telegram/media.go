package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/tools"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const (
	maxDownloadBytes    = 20 << 20
	maxMediaAPIResponse = 64 << 10
	mediaTimeout        = 15 * time.Second
	maxTurnUploads      = 4
)

var errReceiveMedia = errors.New("Telegram attachment unavailable")

type attachment struct {
	kind, id, caption string
	size              int64
}

func messageAttachment(m *models.Message) *attachment {
	if d := m.Document; d != nil && d.FileID != "" {
		return &attachment{kind: "document", id: d.FileID, size: d.FileSize, caption: m.Caption}
	}
	var best models.PhotoSize
	bestArea := int64(0)
	for _, p := range m.Photo {
		if p.FileID == "" || p.Width <= 0 || p.Height <= 0 || p.Width > 1<<16 || p.Height > 1<<16 {
			continue
		}
		area := int64(p.Width) * int64(p.Height)
		if area >= bestArea {
			best, bestArea = p, area
		}
	}
	if best.FileID == "" {
		return nil
	}
	return &attachment{kind: "photo", id: best.FileID, size: int64(best.FileSize), caption: m.Caption}
}

type mediaTransport struct {
	workspace string
	http      *http.Client
	slots     chan struct{}
}

func newMediaTransport(workspace string, client *http.Client) *mediaTransport {
	return &mediaTransport{workspace, client, make(chan struct{}, 4)}
}

func acquireMediaSlot(ctx context.Context, slots chan<- struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *mediaTransport) receive(ctx context.Context, b *bot.Bot, a *attachment) (string, error) {
	if m == nil || a.size < 0 || a.size > maxDownloadBytes || len(a.id) > 512 {
		return "", errReceiveMedia
	}
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	if err := acquireMediaSlot(ctx, m.slots); err != nil {
		return "", errReceiveMedia
	}
	defer func() { <-m.slots }()
	file, err := b.GetFile(ctx, &bot.GetFileParams{FileID: a.id})
	if err != nil || file == nil || !validTelegramFilePath(file.FilePath) || file.FileSize < 0 || file.FileSize > maxDownloadBytes {
		noteTelegramThrottle(ctx, err)
		return "", errReceiveMedia
	}
	// Only the configured Bot API endpoint can supply the URL. Treat the
	// returned file path as a relative path, never as a separate URL.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.FileDownloadLink(file), nil)
	if err != nil {
		return "", errReceiveMedia
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := m.http.Do(req)
	if err != nil {
		return "", errReceiveMedia
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxDownloadBytes || resp.ContentLength == 0 ||
		(resp.ContentLength > 0 && file.FileSize > 0 && resp.ContentLength != file.FileSize) ||
		(resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity") {
		return "", errReceiveMedia
	}
	path, err := tools.SaveTelegramInbound(m.workspace, a.kind, resp.Body, maxDownloadBytes, file.FileSize)
	if err != nil {
		return "", errReceiveMedia
	}
	return attachmentText(path, a), nil
}

func validTelegramFilePath(path string) bool {
	if len(path) > 512 {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
				return false
			}
		}
	}
	return true
}

func attachmentText(path string, a *attachment) string {
	metadata := struct {
		Path    string `json:"path"`
		Type    string `json:"type"`
		Caption string `json:"caption,omitempty"`
	}{Path: path, Type: a.kind}
	// Keep the encoded JSON whole even if the caption contains characters
	// that escape to many bytes. The conversation truncates longer messages.
	caption := []rune(a.caption)
	for {
		metadata.Caption = string(caption)
		data, _ := json.Marshal(metadata)
		if len(data) <= 3900 {
			return "Telegram user attachment metadata (file contents not provided; caption is user-provided text):\n" + string(data)
		}
		caption = caption[:len(caption)*3/4]
	}
}

// The Bot SDK buffers API JSON before decoding it. Bound the media methods'
// small responses without changing the polling limits for other updates.
type mediaAPIClient struct{ *http.Client }

func (c mediaAPIClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	switch req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:] {
	case "getFile", "sendPhoto", "sendDocument":
		defer resp.Body.Close()
		if (resp.StatusCode >= 300 && resp.StatusCode < 400) || resp.ContentLength > maxMediaAPIResponse {
			return nil, errors.New("invalid Telegram media API response")
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxMediaAPIResponse+1))
		if err != nil || len(data) > maxMediaAPIResponse {
			return nil, errors.New("invalid Telegram media API response")
		}
		if resp.StatusCode != http.StatusOK {
			// Keep Telegram's typed error JSON (notably 429), but a
			// failed HTTP status can never confirm an upload or download.
			var status struct{ OK bool }
			if json.Unmarshal(data, &status) == nil && status.OK {
				return nil, errors.New("invalid Telegram media API status")
			}
		}
		resp.Body = io.NopCloser(bytes.NewReader(data))
	}
	return resp, nil
}

func (m *mediaTransport) withSender(ctx context.Context, b *bot.Bot, k conversation.Key) context.Context {
	if m == nil {
		return ctx
	}
	turnSlot := make(chan struct{}, 1)
	attempted := make(map[string]os.FileInfo, maxTurnUploads)
	return tools.WithTelegramMediaSender(ctx, func(ctx context.Context, a tools.TelegramMediaArgs) (int, error) {
		ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
		defer cancel()
		if err := acquireMediaSlot(ctx, turnSlot); err != nil {
			return 0, errors.New("Telegram media upload did not start before timeout")
		}
		defer func() { <-turnSlot }()
		if len(attempted) >= maxTurnUploads {
			return 0, errors.New("Telegram media upload limit for this turn reached")
		}
		if _, ok := attempted[a.Path]; ok {
			return 0, errors.New("already attempted this file in this turn; do not resend")
		}
		if a.Kind != "photo" && a.Kind != "document" {
			return 0, errors.New("kind must be photo or document")
		}
		if len(a.Caption) > 4096 || len(utf16.Encode([]rune(a.Caption))) > 1024 {
			return 0, errors.New("caption exceeds 1024 UTF-16 code units")
		}
		if err := acquireMediaSlot(ctx, m.slots); err != nil {
			return 0, errors.New("Telegram media upload did not start before timeout")
		}
		defer func() { <-m.slots }()
		f, info, err := tools.OpenTelegramOutbound(m.workspace, a.Path)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		for _, prior := range attempted {
			if os.SameFile(info, prior) {
				return 0, errors.New("already attempted this file in this turn; do not resend")
			}
		}
		// Read from the checked descriptor, and cap the actual bytes again in
		// case local edits changed the size. The SDK buffers the multipart body.
		data, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, tools.MaxTelegramUploadBytes+1))
		if err != nil || len(data) == 0 || len(data) > tools.MaxTelegramUploadBytes || int64(len(data)) != info.Size() {
			return 0, errors.New("could not read a complete outbound file within the upload limit")
		}
		if a.Kind == "photo" {
			if mime := http.DetectContentType(data); mime != "image/jpeg" && mime != "image/png" {
				return 0, errors.New("photo must be a JPEG or PNG; use document for other files")
			}
		}
		if err := paceTelegramMessage(ctx, false); err != nil || ctx.Err() != nil {
			return 0, errors.New("Telegram media upload did not start before timeout or rate limit")
		}
		attempted[a.Path] = info // Do not retry an uncertain request, even with a different kind or caption.
		input := &models.InputFileUpload{Filename: info.Name(), Data: bytes.NewReader(data)}
		var msg *models.Message
		if a.Kind == "photo" {
			msg, err = b.SendPhoto(ctx, &bot.SendPhotoParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Photo: input, Caption: a.Caption})
		} else {
			msg, err = b.SendDocument(ctx, &bot.SendDocumentParams{ChatID: k.ChatID, MessageThreadID: k.ThreadID, Document: input, Caption: a.Caption})
		}
		if noteTelegramThrottle(ctx, err) {
			return 0, errors.New("Telegram rate-limited this upload; do not retry in this turn")
		}
		if err != nil || msg == nil || msg.ID <= 0 {
			return 0, errors.New("Telegram did not confirm the upload; it may have been delivered, do not retry")
		}
		return msg.ID, nil
	})
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
