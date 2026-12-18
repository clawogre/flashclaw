package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	"go.uber.org/zap"

	"flashclaw/internal/turnprogress"
)

var (
	errArtifactUnconfirmed = errors.New("artifact delivery was not confirmed by Feishu")
	errArtifactRejected    = errors.New("artifact delivery was rejected by Feishu")
	errArtifactPostFormat  = errors.New("combined post content was rejected by Feishu")
	errArtifactUpload      = errors.New("artifact upload was not acknowledged by Feishu")
	errArtifactImageFormat = errors.New("image representation was rejected by Feishu")
)

type artifactRequestKey struct{}

// Only the attachment status notice failed; this is not a formal reply error.
type artifactStatusNoticeError struct{ cause error }

func (e *artifactStatusNoticeError) Error() string { return "Feishu attachment status notice failed" }
func (e *artifactStatusNoticeError) Unwrap() error { return e.cause }

type artifactUploadReader struct {
	io.Reader
	name string
}

func (r artifactUploadReader) Name() string { return r.name }

func uploadArtifact(ctx context.Context, api *lark.Client, file preparedArtifact) (string, error) {
	if ctx.Err() != nil {
		return "", errArtifactUpload
	}
	ctx = context.WithValue(ctx, artifactRequestKey{}, true)
	original, err := os.Open(file.snapshot)
	if err != nil {
		return "", errArtifactUpload
	}
	defer original.Close()
	data := artifactUploadReader{artifactReader{ctx, original}, file.info.Name()}
	if file.kind == "image" {
		body := larkim.NewCreateImageReqBodyBuilder().ImageType("message").Image(data).Build()
		resp, err := api.Im.Image.Create(ctx, larkim.NewCreateImageReqBuilder().Body(body).Build())
		if err == nil && resp != nil && resp.ApiResp != nil && resp.StatusCode == http.StatusOK && resp.Success() &&
			resp.Data != nil && imageKeyPattern.MatchString(value(resp.Data.ImageKey)) {
			return value(resp.Data.ImageKey), nil
		}
		if err == nil && resp != nil && resp.ApiResp != nil && resp.StatusCode == http.StatusBadRequest &&
			(resp.Data == nil || value(resp.Data.ImageKey) == "") {
			// Upload Image documents HTTP 400 for image size, format, and resolution:
			// https://open.feishu.cn/document/server-docs/im-v1/image/create.md
			switch resp.Code {
			case 234006, 234011, 234039:
				return "", errArtifactImageFormat
			}
		}
	} else {
		return uploadArtifactFile(ctx, api, data)
	}
	return "", errArtifactUpload
}

func uploadArtifactFile(ctx context.Context, api *lark.Client, data artifactUploadReader) (string, error) {
	body := larkim.NewCreateFileReqBodyBuilder().FileType("stream").FileName(data.Name()).File(data).Build()
	resp, err := api.Im.File.Create(ctx, larkim.NewCreateFileReqBuilder().Body(body).Build())
	if err == nil && resp != nil && resp.ApiResp != nil && resp.StatusCode == http.StatusOK && resp.Success() &&
		resp.Data != nil && fileKeyPattern.MatchString(value(resp.Data.FileKey)) {
		return value(resp.Data.FileKey), nil
	}
	return "", errArtifactUpload
}

func combinedArtifactPost(text string, files []preparedArtifact) string {
	nodes := make([]map[string]string, 0, len(files))
	for _, file := range files {
		nodes = append(nodes, map[string]string{"tag": "img", "image_key": file.key})
	}
	return appendArtifactPostRows(richText(text), nodes)
}

func appendArtifactPostRows(content string, nodes []map[string]string) string {
	var post map[string]struct {
		Content [][]json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal([]byte(content), &post); err != nil {
		return ""
	}
	locale := post["zh_cn"]
	for _, fields := range nodes {
		node, _ := json.Marshal(fields)
		locale.Content = append(locale.Content, []json.RawMessage{node})
	}
	post["zh_cn"] = locale
	encoded, _ := json.Marshal(post)
	return string(encoded)
}

func (b bot) deliverArtifacts(ctx context.Context, in incoming, reply string, turn *artifactTurn, authorize func() bool) error {
	if !authorize() {
		return errArtifactRejected
	}
	ctx = context.WithValue(ctx, artifactRequestKey{}, true)
	dir, err := os.MkdirTemp("", "flashclaw-feishu-artifacts-")
	if err != nil {
		return b.reply(ctx, in, richText(appendArtifactNotice(reply, "无法预检原件，整批附件均未发送。")))
	}
	defer os.RemoveAll(dir)
	files, valid := turn.prepare(ctx, dir)
	if !authorize() {
		return errArtifactRejected
	}
	if !valid {
		return b.reply(ctx, in, artifactReport(reply, files, "整批附件均未发送。", "附件投递结果"))
	}
	if err := turn.claimDelivery(); err != nil {
		notice := "无法登记附件投递，整批附件均未发送。"
		if errors.Is(err, fs.ErrExist) {
			notice = "这条消息已登记过附件投递尝试。请先检查原聊天中的送达情况。"
		}
		return b.reply(ctx, in, richText(appendArtifactNotice(reply, notice)))
	}
	key := in.id + in.replyUUIDSuffix
	allImages := true
	for _, file := range files {
		allImages = allImages && file.kind == "image"
	}
	strict := ctx.Value(finalPostReceiptKey{}) != nil
	report := func() error {
		err := errArtifactRejected
		if authorize() {
			err = createPost(ctx, b.artifactAPI, in.chat, key+"\x00artifact_status", artifactReport("附件投递结果", files))
		}
		if strict && err != nil {
			b.artifactReceiptLogger(in).Debug("Feishu attachment status notice failed", zap.Error(err))
			return &artifactStatusNoticeError{cause: err}
		}
		return err
	}
	upload := func(i int) bool {
		if !authorize() {
			return false
		}
		file := &files[i]
		uploadedKey, err := uploadArtifact(ctx, b.artifactAPI, *file)
		if errors.Is(err, errArtifactImageFormat) && authorize() {
			file.kind = "file"
			uploadedKey, err = uploadArtifact(ctx, b.artifactAPI, *file)
		}
		if err != nil {
			file.status = "未发送（上传未获确认）"
			return false
		}
		file.key = uploadedKey
		return true
	}
	if allImages {
		for i := range files {
			if !upload(i) {
				if authorize() && strings.TrimSpace(reply) != "" {
					if err := b.reply(ctx, in, richText(reply)); err != nil {
						return err
					}
				}
				return report()
			}
			allImages = allImages && files[i].kind == "image"
		}
	}
	if allImages {
		content := combinedArtifactPost(reply, files)
		if !authorize() {
			return errArtifactRejected
		}
		if content == "" {
			return report()
		}
		received, err := publishArtifact(ctx, b.artifactAPI, b.artifactReceiptLogger(in), in.chat, key+"\x00artifact_post", "post", content, "")
		if !errors.Is(err, errArtifactPostFormat) {
			acknowledged := artifactImageReceipts(received)
			expected := make(map[string]int)
			for _, file := range files {
				expected[file.key]++
			}
			allConfirmed := err == nil
			for i := range files {
				file := &files[i]
				switch {
				case err != nil:
					file.status = artifactSendStatus(err)
				case acknowledged[file.key] >= expected[file.key]:
					file.status = artifactSendStatus(nil)
				default:
					allConfirmed = false
					b.artifactReceiptLogger(in).Debug("Feishu artifact post missing image receipt",
						zap.String("image_key", file.key), zap.Int("expected_count", expected[file.key]),
						zap.Int("received_count", acknowledged[file.key]))
					file.status = artifactSendStatus(errArtifactUnconfirmed)
				}
			}
			if !allConfirmed {
				if strict && err != nil {
					// A status notice cannot change the answer's delivery outcome.
					_ = report()
					return err
				}
				if _, ok := errors.AsType[*turnprogress.ReplyDeliveryError](err); ok {
					return err
				}
				return report()
			}
			return nil
		}
	}
	if !authorize() {
		return errArtifactRejected
	}
	if strings.TrimSpace(reply) != "" {
		if err := b.reply(ctx, in, richText(reply)); err != nil {
			reportErr := report()
			if strict {
				return err
			}
			return errors.Join(err, reportErr)
		}
	}
	for i := range files {
		file := &files[i]
		if !authorize() || (file.key == "" && !upload(i)) || !authorize() {
			return report()
		}
		content, _ := json.Marshal(map[string]string{file.kind + "_key": file.key})
		_, err := publishArtifact(ctx, b.artifactAPI, b.artifactReceiptLogger(in), in.chat, fmt.Sprintf("%s\x00artifact\x00%d", key, i), file.kind, string(content), file.info.Name())
		file.status = artifactSendStatus(err)
		if err != nil {
			return report()
		}
	}
	return nil
}

func artifactReport(text string, files []preparedArtifact, notices ...string) string {
	// Status rows are Markdown, but filenames within them are literal text.
	nodes := make([]map[string]string, 0, len(notices)+len(files))
	for _, notice := range notices {
		nodes = append(nodes, map[string]string{"tag": "md", "text": notice})
	}
	for i, file := range files {
		line := fmt.Sprintf("%d. %s：%s", i+1, artifactLiteralFilename(file.name), file.status)
		nodes = append(nodes, map[string]string{"tag": "md", "text": line})
	}
	return appendArtifactPostRows(richText(text), nodes)
}

// Escape both CommonMark formatting and Feishu's extension starters. Keep
// the original filename in the upload itself; this is only display text.
func artifactLiteralFilename(name string) string {
	var text strings.Builder
	for _, r := range name {
		if strings.ContainsRune("\\*_`[]<>&!~|@", r) {
			text.WriteByte('\\')
		}
		text.WriteRune(r)
	}
	return text.String()
}

func artifactSendStatus(err error) string {
	if err == nil {
		return "已送达"
	}
	if failure, ok := errors.AsType[*turnprogress.ReplyDeliveryError](err); ok {
		if failure.Outcome == "rejected" {
			return "未发送（飞书拒绝）"
		}
		if failure.Outcome == "not_attempted" {
			return "未发送"
		}
	} else if errors.Is(err, errArtifactRejected) {
		return "未发送（飞书拒绝）"
	}
	return "送达结果不明，请先检查原聊天"
}

func (b bot) artifactReceiptLogger(in incoming) *zap.Logger {
	if b.logger == nil {
		return zap.NewNop()
	}
	logger := b.logger
	if messageID.MatchString(in.id) {
		logger = logger.With(zap.String("source_message_id", in.id))
	}
	if in.artifactTimerTurnID != 0 {
		logger = logger.With(zap.Int64("timer_turn_id", in.artifactTimerTurnID))
	}
	return logger
}

func publishArtifact(ctx context.Context, api *lark.Client, logger *zap.Logger, chat, uuidKey, kind, content, filename string) (string, error) {
	body := createMessageBody(chat, uuidKey, kind, content)
	request, err := json.Marshal(body)
	if err != nil {
		logger.Debug("Feishu artifact publish not attempted", zap.Error(err))
		return "", errArtifactRejected
	}
	logger = logger.With(zap.String("request_uuid", value(body.Uuid)))
	if err := ctx.Err(); err != nil {
		logger.Debug("Feishu artifact publish not attempted", zap.Error(err))
		return "", errArtifactRejected
	}
	logger.Debug("Feishu artifact publish request", zap.String("receive_id_type", "chat_id"), zap.String("request_json", string(request)))
	capture := &artifactResponseCapture{logger: logger}
	ctx = context.WithValue(ctx, artifactResponseKey{}, capture)
	ctx = context.WithValue(ctx, artifactRequestKey{}, true)
	if kind == "post" && ctx.Value(finalPostReceiptKey{}) != nil {
		return publishCombinedReply(ctx, api, logger, chat, uuidKey, content)
	}
	resp, err := requestMessage(ctx, api, chat, uuidKey, kind, content)
	if err != nil || resp == nil || resp.ApiResp == nil {
		last := capture.last()
		outcome, reason := artifactFailureOutcome(last, err)
		fields := []zap.Field{
			zap.Int("http_attempts", len(capture.attempts)), zap.String("outcome", outcome),
			zap.String("reason", reason), zap.Error(err),
		}
		if last != nil {
			fields = append(fields, artifactAttemptFields(last, reason)...)
		}
		logger.Debug("Feishu artifact publish result", fields...)
		return "", errArtifactUnconfirmed
	}
	logger = logger.With(zap.Int("platform_code", resp.Code), zap.String("platform_message", resp.Msg))
	noReceipt := resp.Data == nil || value(resp.Data.MessageId) == ""
	rejection := noReceipt && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests)
	if rejection && kind == "post" {
		if resp.Code == 230025 {
			logger.Debug("Feishu artifact publish result", zap.String("outcome", "rejected"))
			return "", &turnprogress.ReplyDeliveryError{Outcome: "rejected", Original: string(resp.RawBody), Cause: errArtifactRejected}
		}
		if isCombinedPostFormatRejection(resp) {
			logger.Debug("Feishu artifact publish result", zap.String("outcome", "post_format_rejected"))
			return "", errArtifactPostFormat
		}
	}
	if rejection {
		switch resp.Code {
		case 230001, 230002, 230006, 230013, 230017, 230018, 230020, 230022, 230025, 230027,
			230028, 230029, 230034, 230035, 230053, 230054, 230055, 232009, 99991672:
			logger.Debug("Feishu artifact publish result", zap.String("outcome", "rejected"))
			return "", errArtifactRejected
		}
	}
	reason, received := artifactReceipt(resp, chat, kind, content, filename, logger)
	if reason == "" {
		logger.Debug("Feishu artifact publish result", zap.String("outcome", "receipt_valid"), zap.String("message_id", value(resp.Data.MessageId)))
		return received, nil
	}
	logger.Debug("Feishu artifact publish result", zap.String("outcome", "unconfirmed"), zap.String("reason", reason))
	return "", errArtifactUnconfirmed
}

// Only a confirmed, content-specific format rejection licenses another representation.
func isCombinedPostFormatRejection(resp *larkim.CreateMessageResp) bool {
	if resp.Code != 230001 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(resp.Msg)) {
	case "invalid post content", "your request contains an invalid request parameter, ext=invalid post content":
		return true
	default:
		return false
	}
}

// Validate the message itself before examining any embedded image receipts.
func publishCombinedReply(ctx context.Context, api *lark.Client, logger *zap.Logger, chat, uuidKey, content string) (string, error) {
	var response finalPostResponse
	resp, cause := requestMessage(context.WithValue(ctx, finalPostResponseKey{}, &response), api, chat, uuidKey, "post", content)
	id, actualChat, reason, err := checkPostReceipt(resp, cause, &response, chat, true)
	outcome := "acknowledged"
	if failure, ok := errors.AsType[*turnprogress.ReplyDeliveryError](err); ok {
		outcome = failure.Outcome
	}
	if cause == nil && outcome == "rejected" && isCombinedPostFormatRejection(resp) {
		logger.Debug("Feishu artifact publish result", zap.String("outcome", "post_format_rejected"))
		return "", errArtifactPostFormat
	}
	logger.Debug("Feishu artifact publish result", zap.String("outcome", outcome), zap.String("reason", reason),
		zap.String("message_id", id), zap.String("receipt_chat_id", actualChat))
	if err != nil {
		return "", err
	}
	// A valid message ID and chat establish delivery even if the platform
	// omitted the post body or its native image nodes from the receipt.
	if value(resp.Data.MsgType) != "post" || resp.Data.Body == nil {
		return "", nil
	}
	return value(resp.Data.Body.Content), nil
}

// Capture at the HTTP boundary because the SDK discards the response on decode
// failure. Only JSON message publish attempts install this capture; token calls
// and multipart uploads are not counted as message delivery attempts.
type artifactResponseKey struct{}

type artifactResponseCapture struct {
	logger   *zap.Logger
	mu       sync.Mutex
	attempts []*artifactHTTPAttempt
}

type artifactHTTPAttempt struct {
	index       int
	seen        bool
	status      int
	id          string
	contentType string
	body        []byte
	read        bool
	readErr     error
	truncated   bool
	validJSON   bool
	code        *int
	msg         string
	logFields   []zap.Field
}

func (c *artifactResponseCapture) transportError(err error) {
	c.mu.Lock()
	attempt := &artifactHTTPAttempt{index: len(c.attempts) + 1, readErr: err}
	c.attempts = append(c.attempts, attempt)
	logger := c.logger
	c.mu.Unlock()
	// A dial/transport failure yields no status code or receipt id. Log every
	// attempt at the HTTP boundary so a later successful retry cannot hide the
	// real first failure; the final summary is still emitted separately.
	logger.Debug("Feishu artifact publish response",
		zap.Int("http_attempt", attempt.index),
		zap.String("outcome", "no_response"),
		zap.Error(err))
}

func (c *artifactResponseCapture) beginResponse(resp *http.Response) *artifactHTTPAttempt {
	c.mu.Lock()
	defer c.mu.Unlock()
	attempt := &artifactHTTPAttempt{
		index:       len(c.attempts) + 1,
		seen:        true,
		status:      resp.StatusCode,
		id:          (larkcore.ApiResp{Header: resp.Header}).RequestId(),
		contentType: resp.Header.Get("Content-Type"),
	}
	c.attempts = append(c.attempts, attempt)
	return attempt
}

func (c *artifactResponseCapture) last() *artifactHTTPAttempt {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.attempts) == 0 {
		return nil
	}
	return c.attempts[len(c.attempts)-1]
}

func (a *artifactHTTPAttempt) finish(body []byte, truncated bool, readErr error) {
	a.read, a.body, a.truncated, a.readErr = true, body, truncated, readErr
	if readErr == nil {
		a.validJSON = json.Valid(body)
		if a.validJSON {
			// A pointer distinguishes an absent or wrongly typed business code from
			// a real zero; only a decoded number is eligible for platform_code.
			var result struct {
				Code *int   `json:"code"`
				Msg  string `json:"msg"`
			}
			if json.Unmarshal(body, &result) == nil && result.Code != nil {
				a.code, a.msg = result.Code, result.Msg
			}
		}
	}
	fields := []zap.Field{
		zap.Int("http_attempt", a.index), zap.Int("http_status", a.status),
		zap.String("platform_request_id", a.id), zap.String("content_type", a.contentType),
		zap.Bool("response_truncated", a.truncated), zap.Error(a.readErr),
	}
	if a.readErr == nil && artifactLogTextBody(a.contentType, a.body, a.validJSON) {
		fields = append(fields, zap.ByteString("response_body", a.body))
	} else if a.readErr == nil {
		fields = append(fields, zap.Int("omitted_body_bytes", len(a.body)))
	}
	a.logFields = fields
}

func (a *artifactHTTPAttempt) logResponse(logger *zap.Logger) {
	if len(a.logFields) == 0 {
		return
	}
	logger.Debug("Feishu artifact publish response", a.logFields...)
}

func artifactLogTextBody(contentType string, body []byte, validJSON bool) bool {
	return validJSON || (utf8.Valid(body) && (strings.Contains(contentType, "json") || strings.HasPrefix(contentType, "text/")))
}

func artifactFailureOutcome(attempt *artifactHTTPAttempt, err error) (outcome, reason string) {
	if attempt == nil {
		return "not_attempted", "message_endpoint_not_called"
	}
	if !attempt.seen {
		return "no_response", "transport_error_before_response"
	}
	if attempt.readErr != nil {
		return "response_read_error", "response_body_read_failed"
	}
	if !attempt.read {
		return "response_not_read", "response_body_was_not_consumed"
	}
	if attempt.status == http.StatusGatewayTimeout {
		return "server_timeout", "http_504_gateway_timeout"
	}
	if !strings.Contains(attempt.contentType, "application/json") {
		return "unexpected_content_type", "content_type_is_not_json"
	}
	if !attempt.validJSON {
		return "invalid_response_json", "response_body_is_not_valid_json"
	}
	if attempt.status < 200 || attempt.status >= 300 {
		return "unconfirmed", "unexpected_http_status"
	}
	return "sdk_request_error", err.Error()
}

func artifactAttemptFields(attempt *artifactHTTPAttempt, reason string) []zap.Field {
	fields := []zap.Field{
		zap.Int("http_attempt", attempt.index), zap.String("reason", reason),
		zap.Int("http_status", attempt.status), zap.String("platform_request_id", attempt.id),
		zap.String("content_type", attempt.contentType),
	}
	if attempt.validJSON && attempt.code != nil {
		fields = append(fields, zap.Int("platform_code", *attempt.code), zap.String("platform_message", attempt.msg))
	}
	return fields
}

func captureArtifactResponse(req *http.Request, resp *http.Response, err error, final *turnprogress.ReplyResponse) {
	capture, _ := req.Context().Value(artifactResponseKey{}).(*artifactResponseCapture)
	if req.Method != http.MethodPost || req.URL.Path != "/open-apis/im/v1/messages" {
		return
	}
	if err != nil || resp == nil {
		if capture != nil {
			capture.transportError(err)
		}
		return
	}
	var attempt *artifactHTTPAttempt
	if capture != nil {
		attempt = capture.beginResponse(resp)
	}
	if resp.StatusCode == http.StatusGatewayTimeout && (final != nil || attempt != nil) {
		// The SDK closes 504 bodies without reading them. Read once under the
		// HTTP client's deadline, with the same byte limit as artifact logs.
		var data []byte
		var readErr error
		if resp.Body != nil {
			data, readErr = io.ReadAll(io.LimitReader(resp.Body, maxMessageBody+1))
			_ = resp.Body.Close()
			resp.Body = http.NoBody
		}
		truncated := len(data) > maxMessageBody
		if final != nil {
			final.Record(resp.StatusCode, data, readErr == nil && !truncated)
		}
		if attempt != nil {
			if truncated {
				data = data[:maxMessageBody]
			}
			attempt.finish(data, truncated, readErr)
			attempt.logResponse(capture.logger)
		}
		return
	}
	if attempt == nil {
		return
	}
	if resp.Body == nil {
		attempt.finish(nil, false, nil)
		attempt.logResponse(capture.logger)
		return
	}
	resp.Body = &artifactResponseBody{ReadCloser: resp.Body, attempt: attempt, logger: capture.logger}
}

type artifactResponseBody struct {
	io.ReadCloser
	attempt   *artifactHTTPAttempt
	logger    *zap.Logger
	body      bytes.Buffer
	readTotal int64
	truncated bool
}

func (r *artifactResponseBody) Read(p []byte) (int, error) {
	// Hand the caller's full buffer and the underlying n/err back unchanged so a
	// receipt larger than the diagnostic cap is still delivered intact to the
	// SDK. Only the in-memory log prefix is bounded; truncation never fakes EOF.
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.readTotal += int64(n)
		if room := maxMessageBody - r.body.Len(); room > 0 {
			keep := min(n, room)
			_, _ = r.body.Write(p[:keep])
		}
		if r.readTotal > maxMessageBody {
			r.truncated = true
		}
	}
	if err != nil && err != io.EOF {
		r.attempt.readErr = err
	}
	return n, err
}

func (r *artifactResponseBody) Close() error {
	r.attempt.finish(r.body.Bytes(), r.truncated, r.attempt.readErr)
	r.attempt.logResponse(r.logger)
	return r.ReadCloser.Close()
}

func artifactReceipt(resp *larkim.CreateMessageResp, chat, kind, content, filename string, logger *zap.Logger) (reason, received string) {
	switch {
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return "unexpected_http_status", ""
	case !resp.Success():
		return "platform_error", ""
	case kind == "file" && !hasExplicitMessageSuccessCode(resp.RawBody):
		return "missing_success_code", ""
	case resp.Data == nil:
		return "missing_receipt_data", ""
	}
	data := resp.Data
	switch {
	case value(data.MessageId) == "":
		return "missing_message_id", ""
	case !messageID.MatchString(value(data.MessageId)):
		logger.Debug("Feishu artifact receipt mismatch", zap.String("field", "message_id"),
			zap.String("expected_pattern", messageID.String()), zap.String("actual", value(data.MessageId)))
		return "invalid_message_id", ""
	case value(data.ChatId) != chat:
		logArtifactMismatch(logger, "chat_id", chat, value(data.ChatId))
		return "chat_id_mismatch", ""
	case value(data.MsgType) != kind:
		logArtifactMismatch(logger, "msg_type", kind, value(data.MsgType))
		return "msg_type_mismatch", ""
	case data.Body == nil:
		return "missing_receipt_body", ""
	}
	received = value(data.Body.Content)
	if kind == "post" {
		return "", received
	}
	type attachmentBody struct {
		FileKey  string `json:"file_key"`
		FileName string `json:"file_name"`
		ImageKey string `json:"image_key"`
	}
	var want, got attachmentBody
	if err := json.Unmarshal([]byte(content), &want); err != nil {
		logger.Debug("Feishu artifact content decode failed", zap.String("side", "request"), zap.Error(err))
		return "invalid_request_content", ""
	}
	if err := json.Unmarshal([]byte(received), &got); err != nil {
		logger.Debug("Feishu artifact content decode failed", zap.String("side", "receipt"), zap.Error(err))
		return "invalid_receipt_content", ""
	}
	if kind == "file" {
		if filename != "" && got.FileName != "" && got.FileName != filename {
			logArtifactMismatch(logger, "file_name", filename, got.FileName)
			return "artifact_filename_mismatch", ""
		}
		// Feishu can allocate a new resource key when creating the message.
		// Require the uploaded filename to corroborate a different valid key.
		if fileKeyPattern.MatchString(want.FileKey) && fileKeyPattern.MatchString(got.FileKey) &&
			(want.FileKey == got.FileKey || (filename != "" && got.FileName == filename)) {
			return "", received
		}
		logArtifactMismatch(logger, "file_key", want.FileKey, got.FileKey)
		return "artifact_key_mismatch", ""
	}
	if kind != "image" || want.ImageKey == "" || want.ImageKey != got.ImageKey {
		logArtifactMismatch(logger, "image_key", want.ImageKey, got.ImageKey)
		return "artifact_key_mismatch", ""
	}
	return "", received
}

func logArtifactMismatch(logger *zap.Logger, field, expected, actual string) {
	logger.Debug("Feishu artifact receipt mismatch", zap.String("field", field),
		zap.String("expected", expected), zap.String("actual", actual))
}

// Feishu can reserialize post content. Count confirmed native image nodes
// independently so a partial receipt preserves known delivery.
func artifactImageReceipts(received string) map[string]int {
	type locale struct {
		Content [][]struct {
			Tag string `json:"tag"`
			Key string `json:"image_key"`
		} `json:"content"`
	}
	var got locale
	if json.Unmarshal([]byte(received), &got) != nil {
		return nil
	}
	if got.Content == nil {
		var localized map[string]locale
		if json.Unmarshal([]byte(received), &localized) != nil {
			return nil
		}
		got = localized["zh_cn"]
	}
	keys := make(map[string]int)
	for _, row := range got.Content {
		for _, node := range row {
			if node.Tag == "img" && node.Key != "" {
				keys[node.Key]++
			}
		}
	}
	return keys
}
