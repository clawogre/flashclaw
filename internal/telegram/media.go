package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/tools"
	"flashclaw/internal/turnprogress"
	"flashclaw/internal/vision"
)

const (
	maxDownloadBytes    = 20 << 20
	maxMediaAPIResponse = 64 << 10
	mediaTimeout        = 15 * time.Second
)

var (
	errReceiveMedia       = errors.New("unavailable Telegram attachment")
	errMediaDownloadLimit = errors.New("download size limit exceeded for Telegram attachment")
)

type attachment struct {
	kind, id, fileName, caption string
	fallbackStem                string
	size                        int64
}

// Native audio uses the existing document receipt and album format. Keep the
// Telegram kind on the attachment for single-message metadata and diagnostics.
func (a *attachment) receiptKind() string {
	if a.kind == "audio" {
		return "document"
	}
	return a.kind
}

func messageAttachment(m *models.Message) *attachment {
	if d := m.Document; d != nil && d.FileID != "" {
		return &attachment{kind: "document", id: d.FileID, size: d.FileSize, fileName: d.FileName, caption: m.Caption}
	}
	if a := m.Audio; a != nil {
		return &attachment{kind: "audio", id: a.FileID, size: a.FileSize, fileName: a.FileName, caption: m.Caption}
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
	if best.FileID != "" {
		return &attachment{kind: "photo", id: best.FileID, size: int64(best.FileSize), caption: m.Caption}
	}
	if v := m.Video; v != nil {
		return &attachment{kind: "video", id: v.FileID, size: int64(v.FileSize), fileName: v.FileName, caption: m.Caption}
	}
	if v := m.VideoNote; v != nil {
		return &attachment{kind: "video_note", id: v.FileID, size: int64(v.FileSize), caption: m.Caption}
	}
	if v := m.Voice; v != nil {
		return &attachment{kind: "voice", id: v.FileID, size: v.FileSize, caption: m.Caption}
	}
	return nil
}

type mediaTransport struct {
	workspace string
	dataDir   string
	http      *http.Client
	slots     chan struct{}
	images    vision.Storage
	groups    telegramMediaGroups
	now       func() time.Time
}

func newMediaTransport(workspace string, client *http.Client) *mediaTransport {
	m := &mediaTransport{workspace: workspace, slots: make(chan struct{}, 4), now: time.Now}
	if client != nil {
		copy := *client
		// The download URL contains the bot token. Do not follow redirects,
		// including when callers supply a separate download client.
		copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		m.http = &copy
	}
	return m
}

func (m *mediaTransport) mediaRoot() string {
	if m.dataDir != "" {
		return m.dataDir
	}
	return m.workspace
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
	var staged stagedAttachments
	defer staged.finish()
	path, err := m.stage(ctx, b, a, nil, &staged)
	if err != nil {
		return "", err
	}
	text := attachmentText(path, a)
	if text == "" {
		return "", errReceiveMedia
	}
	staged.committed = true
	return text, nil
}

type stagedAttachments struct {
	finishFiles []func(bool)
	committed   bool
}

func (s *stagedAttachments) track(finish func(bool)) {
	s.finishFiles = append(s.finishFiles, finish)
}

func (s *stagedAttachments) finish() {
	for _, finish := range s.finishFiles {
		finish(s.committed)
	}
}

func (m *mediaTransport) stage(ctx context.Context, b *bot.Bot, a *attachment, admit func(string) error, staged *stagedAttachments) (string, error) {
	var path string
	if err := m.download(ctx, b, a, maxDownloadBytes, func(_ context.Context, body io.Reader, size int64, remotePath string) error {
		fileName := a.fileName
		if a.kind == "voice" {
			fileName = remotePath
		} else if a.kind == "audio" && fileName == "" {
			fileName = filepath.Base(remotePath)
		} else if isVideoAttachment(a.kind) && fileName == "" {
			fileName = a.kind + strings.ToLower(filepath.Ext(remotePath))
		}
		var err error
		path, err = tools.SaveTelegramInbound(m.mediaRoot(), m.now(), a.kind, fileName, a.fallbackStem, body, maxDownloadBytes, size, admit, staged.track)
		return err
	}); err != nil {
		return "", errReceiveMedia
	}
	if m.dataDir != "" {
		path = filepath.Join(m.mediaRoot(), filepath.FromSlash(path))
	}
	return path, nil
}

// download holds a common slot through consumption. The caller enforces max
// on bytes read from the body as well as its own file or image validation.
func (m *mediaTransport) download(ctx context.Context, b *bot.Bot, a *attachment, limit int64, consume func(context.Context, io.Reader, int64, string) error) error {
	if m == nil || m.http == nil || a == nil || a.size < 0 || len(a.id) == 0 || len(a.id) > 512 {
		return errReceiveMedia
	}
	if a.size > limit {
		return errMediaDownloadLimit
	}
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	if err := acquireMediaSlot(ctx, m.slots); err != nil {
		return errReceiveMedia
	}
	defer func() { <-m.slots }()
	file, err := b.GetFile(ctx, &bot.GetFileParams{FileID: a.id})
	if err != nil || file == nil || !validTelegramFilePath(file.FilePath) || file.FileSize < 0 {
		return errReceiveMedia
	}
	if file.FileSize > limit {
		return errMediaDownloadLimit
	}
	// Only the configured Bot API endpoint can supply the URL. Treat the
	// returned file path as a relative path, never as a separate URL.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.FileDownloadLink(file), nil)
	if err != nil {
		return errReceiveMedia
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := m.http.Do(req)
	if err != nil {
		return errReceiveMedia
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength == 0 ||
		(resp.Header.Get("Content-Encoding") != "" && resp.Header.Get("Content-Encoding") != "identity") {
		return errReceiveMedia
	}
	if resp.ContentLength > limit {
		return errMediaDownloadLimit
	}
	if resp.ContentLength > 0 && file.FileSize > 0 && resp.ContentLength != file.FileSize {
		return errReceiveMedia
	}
	return consume(ctx, inboundfiles.Count(ctx, resp.Body, max(file.FileSize, resp.ContentLength)), file.FileSize, file.FilePath)
}

func validTelegramFilePath(path string) bool {
	if len(path) > 512 {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
		for _, c := range part {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' {
				continue
			}
			return false
		}
	}
	return true
}

func attachmentText(path string, a *attachment) string {
	metadata := struct {
		Path    string `json:"path"`
		Type    string `json:"type"`
		Caption string `json:"caption,omitempty"`
	}{Path: path, Type: a.kind, Caption: a.caption}
	data, _ := json.Marshal(metadata)
	return "Telegram user attachment metadata (file contents not provided; caption is user-provided text):\n" + string(data)
}

// The Bot SDK buffers API JSON before decoding it. Bound the media methods'
// small responses without changing the polling limits for other updates.
type mediaAPIClient struct{ *http.Client }

// Telegram embeds its token in the request URL. Keep transport failures
// separate from Bot API response diagnostics while preserving their causes.
type telegramTransportError struct{ cause error }

func (*telegramTransportError) Error() string   { return "Telegram HTTP request failed" }
func (e *telegramTransportError) Unwrap() error { return e.cause }

type richPhotoUploadKey struct{}

func (c mediaAPIClient) Do(req *http.Request) (*http.Response, error) {
	method := req.URL.Path[strings.LastIndexByte(req.URL.Path, '/')+1:]
	if method == "editMessageText" && req.Context().Value(richProgressEditKey{}) != nil {
		var err error
		req, err = omitProgressEditText(req)
		if err != nil {
			return nil, err
		}
	}
	upload := method == "sendPhoto" || method == "sendDocument" ||
		(method == "sendRichMessage" && req.Context().Value(richPhotoUploadKey{}) != nil)
	attempt, _ := req.Context().Value(outboxAttemptKey{}).(*outboxAttempt)
	if attempt != nil {
		attempt.checked = true
	}
	if upload || attempt != nil {
		// The SDK provides a rewindable body. Keep each send or edit to one attempt,
		// including at the HTTP transport layer.
		req = req.Clone(req.Context())
		req.GetBody = nil
	}
	var response *turnprogress.ReplyResponse
	if capture, ok := req.Context().Value(telegramSendResponseKey{}).(*telegramSendResponse); ok && method == capture.method {
		response = new(turnprogress.ReplyResponse)
		capture.last.Store(response)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, &telegramTransportError{err}
	}
	if attempt != nil {
		attempt.status = resp.StatusCode
	}
	checkThrottle := attempt != nil && resp.StatusCode == http.StatusTooManyRequests
	if !upload && method != "getFile" && !checkThrottle {
		if response != nil {
			resp, err = response.Capture(resp)
			if err != nil {
				return nil, &telegramTransportError{err}
			}
		}
		return resp, nil
	}
	defer resp.Body.Close()
	if (resp.StatusCode >= 300 && resp.StatusCode < 400) || resp.ContentLength > maxMediaAPIResponse {
		if response != nil {
			response.Record(resp.StatusCode, nil, false)
		}
		return nil, errors.New("invalid Telegram media API response")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMediaAPIResponse+1))
	complete := err == nil && len(data) <= maxMediaAPIResponse
	if response != nil {
		response.Record(resp.StatusCode, data, complete)
	}
	if !complete {
		return nil, errors.New("invalid Telegram media API response")
	}
	if checkThrottle {
		var rejection struct {
			OK        *bool           `json:"ok"`
			ErrorCode int             `json:"error_code"`
			Result    json.RawMessage `json:"result"`
		}
		if jsonv2.Unmarshal(data, &rejection) != nil || rejection.OK == nil || *rejection.OK ||
			rejection.ErrorCode != http.StatusTooManyRequests ||
			(len(rejection.Result) != 0 && string(rejection.Result) != "null") {
			return nil, errTelegramUnconfirmed
		}
		attempt.verified429 = true
	} else if upload {
		// Only a coherent Bot API rejection can allow a later fallback.
		// The SDK itself uses the JSON error code regardless of HTTP status.
		if !validUploadResponse(resp.StatusCode, data) {
			return nil, errors.New("invalid Telegram upload response")
		}
	} else if resp.StatusCode != http.StatusOK {
		var status struct{ OK bool }
		if json.Unmarshal(data, &status) == nil && status.OK {
			return nil, errors.New("invalid Telegram media API status")
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

func validUploadResponse(statusCode int, data []byte) bool {
	var envelope struct {
		OK          *bool           `json:"ok"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	if jsonv2.Unmarshal(data, &envelope, jsonv2.RejectUnknownMembers(true)) != nil || envelope.OK == nil {
		return false
	}
	if *envelope.OK {
		return statusCode == http.StatusOK && envelope.ErrorCode == 0
	}
	return statusCode >= 400 && statusCode == envelope.ErrorCode && strings.TrimSpace(envelope.Description) != "" &&
		(len(envelope.Result) == 0 || string(envelope.Result) == "null")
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
