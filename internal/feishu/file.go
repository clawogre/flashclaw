package feishu

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"go.uber.org/zap"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/config"
	"flashclaw/internal/conversation"
	"flashclaw/internal/inboundfiles"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/tools"
)

const (
	maxFileDownload   = 1_000_000_000 // 1 GB
	fileRequestLimit  = 15 * time.Second
	fileDownloadLimit = 3 * time.Minute
	fileFailureNotice = "无法读取或保存这份文件。请检查引用并重新发送文件（最大 1 GB）。"
)

var (
	fileParentPath          = regexp.MustCompile(`^/open-apis/im/v1/messages/om_[A-Za-z0-9]{1,128}$`)
	fileKeyPattern          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	errFileUnavailable      = errors.New("inbound file unavailable")
	errFileParentUnverified = errors.New("quoted message could not be verified")
	errFileDownloadLimit    = errors.New("file API response exceeds byte limit")
)

type fileIngress struct {
	api          *lark.Client
	http         *imageBoundHTTPClient
	baseURL      string
	identity     larkcore.SelfBuiltTenantAccessTokenReq
	slots        chan struct{}
	resourceIdle time.Duration // Zero uses the production idle timeout.
	now          func() time.Time

	// Only accessed while holding the file slot.
	token       string
	tokenExpiry time.Time
}

func newFileIngress(cfg config.Feishu, baseURL string, client *imageBoundHTTPClient) *fileIngress {
	api := lark.NewClient(cfg.AppID, cfg.AppSecret, lark.WithOpenBaseUrl(baseURL),
		lark.WithLogger(quietSDK{}), lark.WithHttpClient(client))
	return &fileIngress{
		api: api, http: client, baseURL: baseURL, slots: make(chan struct{}, 1), now: time.Now,
		identity: larkcore.SelfBuiltTenantAccessTokenReq{AppID: cfg.AppID, AppSecret: cfg.AppSecret},
	}
}

// Leave up to a minute of headroom without discarding most of a short-lived token.
func fileTokenCacheTTL(expireSeconds int) time.Duration {
	const maxDurationSeconds = int64((1<<63 - 1) / time.Second)
	ttl := time.Duration(min(int64(expireSeconds), maxDurationSeconds)) * time.Second
	return ttl - min(ttl/2, time.Minute)
}

// openFile must be called with the file slot held.
func (f *fileIngress) openFile(ctx context.Context, source, key string) (*http.Response, error) {
	if !messageID.MatchString(source) || !fileKeyPattern.MatchString(key) {
		return nil, errFileUnavailable
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := f.ensureFileToken(ctx); err != nil {
		return nil, err
	}
	resp, err := f.openMessageResource(ctx, source, key, "file")
	if !errors.Is(err, errResourceNeedsRange) {
		return resp, err
	}
	part := extendedPart{source: source, key: key, kind: "file"}
	reader := &rangedResource{open: func(header string) (*http.Response, error) {
		return f.openExtendedResource(ctx, part, header)
	}}
	if err := reader.next(); err != nil {
		return nil, err
	}
	if reader.total > maxFileDownload {
		_ = reader.Close()
		return nil, errFileDownloadLimit
	}
	return &http.Response{Body: reader, ContentLength: reader.total}, nil
}

func (f *fileIngress) ensureFileToken(ctx context.Context) error {
	if f.token == "" || !time.Now().Before(f.tokenExpiry) {
		start := time.Now()
		token, err := f.api.GetTenantAccessTokenBySelfBuiltApp(ctx, &f.identity)
		if err != nil || token == nil || token.ApiResp == nil || token.StatusCode != http.StatusOK ||
			!token.Success() || token.TenantAccessToken == "" || token.Expire <= 0 {
			return errFileUnavailable
		}
		f.token = token.TenantAccessToken
		f.tokenExpiry = start.Add(fileTokenCacheTTL(token.Expire))
	}
	return nil
}

// openMessageResource requires the caller to hold the file slot and a valid tenant token.
func (f *fileIngress) openMessageResource(ctx context.Context, source, key, kind string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		f.baseURL+"/open-apis/im/v1/messages/"+source+"/resources/"+key+"?type="+kind, nil)
	if err != nil {
		return nil, errFileUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != http.StatusOK || (mediaType == "application/json" && resp.Header.Get("Content-Disposition") == "") {
		defer resp.Body.Close()
		code := resourceErrorCode(ctx, resp)
		if code == 234037 && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			return nil, errResourceNeedsRange
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusOK {
			f.token = ""
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errFileUnavailable
	}
	if resp.Header.Get("Content-Range") != "" {
		_ = resp.Body.Close()
		return nil, errResourceRange
	}
	return resp, nil
}

func (in incoming) hasFileCandidate() bool {
	return in.extended != nil || in.fileBody != nil || in.fileParent != "" || in.hasPostFiles()
}

func (in incoming) hasPostFiles() bool {
	return in.postMedia != nil && len(in.postMedia.fileBodies) != 0
}

func (in incoming) pendingFileCheck() bool {
	return in.unresolvedFileQuote() || ((in.extended != nil || in.directFile()) && !in.receiptChecked)
}

func (in incoming) directFile() bool {
	return in.hasPostFiles() || (in.fileBody != nil && in.fileParent == "")
}

func (in incoming) unresolvedFileQuote() bool {
	return in.fileParent != "" && in.extended == nil && in.fileBody == nil && in.fileErr == nil
}

func (f *fileIngress) parentFile(ctx context.Context, in incoming) (*string, *extendedInbound, error) {
	if !in.group || !messageID.MatchString(in.fileParent) || in.fileParent == in.id {
		return nil, nil, errFileParentUnverified
	}
	resp, parent, err := f.lookupInboundMessage(ctx, in.fileParent, in.chat, false)
	if err != nil {
		return nil, nil, err
	}
	kind := value(parent.MsgType)
	if isExtendedInbound(kind) {
		content := ""
		if parent.Body != nil {
			content = value(parent.Body.Content)
		}
		if kind == "interactive" && strings.TrimSpace(content) == "" {
			// A verified card may have no readable body. Keep the native
			// quote and the user's text, not a nonexistent attachment.
			return nil, nil, nil
		}
		if content == "" {
			return nil, nil, errFileUnavailable
		}
		return nil, &extendedInbound{kind: kind, source: in.fileParent, content: content, pack: resp}, nil
	}
	if value(parent.MsgType) != "file" {
		return nil, nil, nil
	}
	if parent.Body == nil || parent.Body.Content == nil {
		return nil, nil, errFileUnavailable
	}
	return parent.Body.Content, nil, nil
}

func (b bot) checkFileReplay(ctx context.Context, id string) error {
	// File registration and its turn input commit together, even across restarts.
	_, parts, err := b.scoped.MediaBundle(ctx, id, "")
	if err != nil {
		return err
	}
	if len(parts) != 0 {
		return errFileAlreadyReceived
	}
	return nil
}

func (b bot) inspectFileCandidate(ctx context.Context, in incoming, key conversation.Key, scope feishuScope) incoming {
	request, cancel := context.WithTimeout(ctx, fileRequestLimit)
	defer cancel()
	var replayErr error
	if scopeFor(b.cfg, in) != scope || !b.matchesAuthorizedScope(request, key, scope) {
		replayErr = errFileUnavailable
	} else {
		replayErr = b.checkFileReplay(request, in.id)
	}
	if in.extended != nil || in.directFile() {
		// Only a positive receipt can change the queue. A fresh file or a
		// failed check still belongs to its standalone turn, which rechecks.
		in.receiptChecked = true
		if errors.Is(replayErr, errFileAlreadyReceived) {
			in.fileErr = replayErr
		}
		return in
	}
	if in.fileErr = replayErr; in.fileErr != nil {
		return in
	}
	if b.questions.isActiveCard(scope, in.fileParent) {
		// A reply to our current question is an answer, not an import of
		// the card. Keep the native reply ID for the text turn.
		in.fileParent = ""
		return in
	}
	if b.files == nil {
		in.fileErr = errFileParentUnverified
		return in
	}
	select {
	case b.files.slots <- struct{}{}:
		defer func() { <-b.files.slots }()
	case <-request.Done():
		in.fileErr = errFileParentUnverified
		return in
	}
	in.fileBody, in.extended, in.fileErr = b.files.parentFile(request, in)
	if in.fileBody == nil && in.fileErr == nil {
		in.fileParent = ""
	}
	return in
}

// discardUnverifiedFileQuote drops the attachment candidate, not the native reply ID.
func (in *incoming) discardUnverifiedFileQuote() bool {
	if !errors.Is(in.fileErr, errFileParentUnverified) {
		return false
	}
	in.fileParent = ""
	in.fileErr = nil
	return true
}

type stagedFeishuFile struct {
	root      *os.Root
	ref, text string
	release   func()
	reused    bool
}

func (b bot) ingestFile(ctx context.Context, in incoming, key conversation.Key, scope feishuScope, part int, beforeDownload func()) (stagedFeishuFile, error) {
	return b.stageFile(ctx, in, key, scope, part, beforeDownload, false)
}

// An asynchronous part checked its own durable receipt. A sibling's receipt
// must not reject the remainder of the same post.
func (b bot) stageFile(ctx context.Context, in incoming, key conversation.Key, scope feishuScope, part int, beforeDownload func(), partChecked bool) (_ stagedFeishuFile, retErr error) {
	fields := []zap.Field{zap.String("chat_id", scope.ChatID), zap.String("message_id", in.id), zap.Int("part", part)}
	stage, reason := "validate", ""
	servicelog.Debug(ctx, "Feishu file ingress", append(fields, zap.String("outcome", "started"))...)
	defer func() {
		outcome := "staged"
		switch {
		case errors.Is(retErr, errFileAlreadyReceived):
			outcome = "duplicate_skipped"
		case retErr != nil:
			outcome = "failed"
		}
		fields = append(fields, zap.String("stage", stage), zap.String("outcome", outcome), zap.String("reason", reason))
		if retErr != nil && (stage == "download" || stage == "stage_file") {
			// Transport and disk errors can embed resource keys or local paths.
			kind := "other"
			switch {
			case errors.Is(retErr, context.DeadlineExceeded):
				kind = "deadline_exceeded"
			case errors.Is(retErr, context.Canceled):
				kind = "context_canceled"
			case errors.Is(retErr, errFileDownloadLimit):
				kind = "download_size_limit"
			case errors.Is(retErr, os.ErrPermission):
				kind = "permission_denied"
			}
			fields = append(fields, zap.String("error_kind", kind))
		}
		servicelog.Debug(ctx, "Feishu file ingress", fields...)
	}()
	if in.fileErr != nil {
		stage, reason = "candidate", "candidate_unavailable"
		if errors.Is(in.fileErr, errFileAlreadyReceived) {
			stage, reason = "dedupe", "already_received"
		}
		return stagedFeishuFile{}, in.fileErr
	}
	if b.files == nil || !b.matchesAuthorizedScope(ctx, key, scope) {
		stage, reason = "authorize", "scope_or_transport_unavailable"
		return stagedFeishuFile{}, errFileUnavailable
	}
	request, cancel := context.WithTimeout(ctx, fileRequestLimit)
	defer cancel()
	source, raw := in.id, in.fileBody
	if in.fileParent != "" {
		source = in.fileParent
	} else if !partChecked {
		if err := b.checkFileReplay(request, in.id); err != nil {
			stage, reason = "dedupe", "receipt_lookup_failed"
			if errors.Is(err, errFileAlreadyReceived) {
				reason = "already_received"
			}
			return stagedFeishuFile{}, err
		}
	}
	stage = "validate"
	var body struct {
		Key  string `json:"file_key"`
		Name string `json:"file_name"`
	}
	if raw == nil || len(*raw) > maxMessageBody || json.Unmarshal([]byte(*raw), &body) != nil ||
		!fileKeyPattern.MatchString(body.Key) || !tools.ValidFeishuInboundName(body.Name) {
		reason = "invalid_metadata"
		return stagedFeishuFile{}, errFileUnavailable
	}

	stage = "open_data_root"
	root, err := b.scoped.FeishuDataRoot(request)
	if err != nil {
		reason = "data_root_unavailable"
		return stagedFeishuFile{}, err
	}
	replaceMissing := false
	if in.group && in.fileParent != "" {
		stage = "lookup_parent_receipt"
		_, parts, err := b.scoped.MediaBundle(request, in.fileParent, "")
		if err != nil {
			reason = "receipt_lookup_failed"
			return stagedFeishuFile{}, err
		}
		if len(parts) == 1 && parts[0].Kind == "document" && parts[0].FileRef != nil {
			ref := *parts[0].FileRef
			if b.scoped.CheckAttachment(request, in.fileParent, parts[0].Part) == nil {
				base, err := filepath.Abs(root.Name())
				if err != nil {
					reason = "data_root_unavailable"
					return stagedFeishuFile{}, err
				}
				stage = "reuse_parent_file"
				return stagedFeishuFile{ref: ref, reused: true, text: feishuInboundFileText(body.Name, filepath.Join(base, filepath.FromSlash(ref)))}, nil
			}
			// The old registration still owns its path, even when bytes are gone.
			replaceMissing = true
		}
	}
	if beforeDownload != nil {
		beforeDownload()
	}
	stage = "wait_slot"
	select {
	case b.files.slots <- struct{}{}:
		defer func() { <-b.files.slots }()
	case <-request.Done():
	}
	if err := request.Err(); err != nil {
		reason = "context_canceled"
		if errors.Is(err, context.DeadlineExceeded) {
			reason = "deadline_exceeded"
		}
		return stagedFeishuFile{}, err
	}
	stage = "download"
	download, finishDownload := context.WithTimeout(ctx, fileDownloadLimit)
	defer finishDownload()
	resp, err := b.files.openFile(download, source, body.Key)
	if err != nil {
		reason = "download_failed"
		return stagedFeishuFile{}, err
	}
	defer resp.Body.Close()
	if err := download.Err(); err != nil {
		reason = "request_ended"
		return stagedFeishuFile{}, err
	}
	storedName := body.Name
	if in.hasPostFiles() || replaceMissing {
		storedName = postFileStoredName(scope, in.id, part, body.Name)
	}
	stage = "stage_file"
	var staged stagedFeishuFile
	path, err := tools.SaveFeishuInbound(root, b.files.now(), storedName, inboundfiles.Count(download, resp.Body, resp.ContentLength), maxFileDownload, func(ref string) error {
		var err error
		staged.release, err = b.scoped.ClaimInbound(download, ref)
		return err
	}, func(ref string) error {
		staged.root, staged.ref = root, ref
		return download.Err()
	})
	if err != nil {
		reason = "staging_failed"
		if staged.release != nil {
			staged.release()
		}
		return stagedFeishuFile{}, err
	}
	staged.text = feishuInboundFileText(body.Name, path)
	return staged, nil
}

func feishuInboundFileText(name, path string) string {
	return fmt.Sprintf("飞书入站文件：\n文件名：%q\n本地路径：%q", name, path)
}

var errFileAlreadyReceived = errors.New("inbound file already registered")

// Do not let a failure notice delay a wait result or a later follow-up.
func (b bot) followUpFileFailureReporter(ctx context.Context, pending *sync.WaitGroup) func(incoming) {
	return func(in incoming) {
		pending.Go(func() { b.reportFileFailure(ctx, in, false) })
	}
}

func (b bot) reportFileFailure(ctx context.Context, in incoming, terminal bool) {
	if ctx.Err() != nil {
		return
	}
	b.logger.Warn("Feishu inbound file unavailable")
	request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
	defer cancel()
	in.replyUUIDSuffix = "\x00file_failure"
	if terminal {
		debugTracker(ctx).SetPhase(busyturn.Send)
	}
	if b.reply(request, in, richText(fileFailureNotice)) != nil {
		b.logger.Warn("Feishu file notice failed")
	}
}
