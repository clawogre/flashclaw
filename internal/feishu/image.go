package feishu

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

const (
	maxImageDownload        = 16 << 20
	sdkRequestTimeout       = 15 * time.Second
	imageRequestLimit       = 15 * time.Second
	postImagesFailureNotice = "无法读取这组图片。请检查图片是否有效，或分批发送（每条富文本最多 10 张静态图片）。"
	imageFailureNotice      = "无法读取这张图片。请重新发送一张清晰的静态图片（JPEG、PNG、GIF 或 WebP，最大 16 MiB）。"
)

var (
	imageKeyPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	messageResourcePath   = regexp.MustCompile(`^/open-apis/im/v1/messages/om_[A-Za-z0-9]{1,128}/resources/[A-Za-z0-9_-]{1,128}$`)
	errImageUnavailable   = errors.New("inbound image unavailable")
	errImageDownloadLimit = errors.New("image download exceeds byte limit")
)

func parseImageKey(raw string) string {
	var body struct {
		Key string `json:"image_key"`
	}
	if len(raw) > 1024 || json.Unmarshal([]byte(raw), &body, json.RejectUnknownMembers(true)) != nil ||
		!imageKeyPattern.MatchString(body.Key) {
		return ""
	}
	return body.Key
}

type imageIngress struct {
	api   *lark.Client
	slots chan struct{}
}

func (b bot) scopedImages(ctx context.Context, key conversation.Key, scope feishuScope) (vision.Storage, error) {
	if err := b.scoped.Authorize(ctx, feishuIdentity(scope), key); err != nil {
		return nil, err
	}
	return b.scoped.Images, nil
}

func (b bot) turnImages(ctx context.Context, key conversation.Key, scope feishuScope, allowEmpty bool) (vision.Storage, error) {
	images, err := b.scopedImages(ctx, key, scope)
	if err != nil || allowEmpty {
		return images, err
	}
	present, err := b.scoped.HasImages(ctx)
	if err != nil || !present {
		return nil, err
	}
	return images, nil
}

func (b bot) warnImageReplay(err error) {
	if err != nil {
		b.logger.Warn("Feishu image replay unavailable")
	}
}

func (b bot) imageImportWorkspace(scope feishuScope) string {
	if b.registry != nil && b.authorizes(scope) {
		return b.registry.Workspace()
	}
	return ""
}

func (b bot) bindImageImport(ctx context.Context, scope feishuScope, key conversation.Key, images vision.Storage, workspace string, claimed func() bool) context.Context {
	if images == nil || workspace == "" {
		return ctx
	}
	checkScope := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !allowsScope(b.cfg, scope) || !b.matchesAuthorizedScope(ctx, key, scope) {
			return errImageUnavailable
		}
		return nil
	}
	if checkScope(ctx) != nil {
		return ctx
	}
	authorize := func(ctx context.Context) error {
		if claimed != nil && !claimed() {
			return errImageUnavailable
		}
		return checkScope(ctx)
	}
	return tools.WithScopedImageImport(ctx, images, workspace, authorize, authorize)
}

func (i *imageIngress) ingest(ctx context.Context, message, key string, images vision.Storage) (string, error) {
	if i == nil || !imageKeyPattern.MatchString(key) {
		return "", errImageUnavailable
	}
	// Serialize downloads and normalization across Feishu chat workers.
	select {
	case i.slots <- struct{}{}:
		defer func() { <-i.slots }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	request, cancel := context.WithTimeout(ctx, imageRequestLimit)
	defer cancel()
	req := larkim.NewGetMessageResourceReqBuilder().MessageId(message).FileKey(key).Type("image").Build()
	resp, err := i.api.Im.MessageResource.Get(request, req, larkcore.WithFileDownload())
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK || resp.File == nil {
		return "", errImageUnavailable
	}
	id, err := images.Put(ctx, resp.File)
	if err != nil {
		return "", errImageUnavailable
	}
	return id, nil
}

// Bound resource responses before the SDK or the streaming file path consumes them.
type imageBoundHTTPClient struct {
	ordinary http.Client
	image    http.Client
}

func newImageBoundHTTPClient(transport http.RoundTripper) *imageBoundHTTPClient {
	return &imageBoundHTTPClient{
		// Match the SDK client created by WithReqTimeout, including default redirects.
		ordinary: http.Client{Transport: transport, Timeout: sdkRequestTimeout},
		image: http.Client{
			Transport: transport, Timeout: imageRequestLimit,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (c *imageBoundHTTPClient) Do(req *http.Request) (*http.Response, error) {
	if _, ok := req.Context().Value(extendedResourceKey{}).(bool); ok && req.Method == http.MethodGet &&
		(messageResourcePath.MatchString(req.URL.EscapedPath()) || fileParentPath.MatchString(req.URL.EscapedPath())) {
		// The authenticated Feishu response, not a legacy file/image cap,
		// determines the size. Keep redirect handling and request-context limits.
		client := c.image
		client.Timeout = 0
		return client.Do(req)
	}
	if artifact, _ := req.Context().Value(artifactRequestKey{}).(bool); artifact {
		client := c.ordinary
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return sendWithFinalPostCapture(&client, req)
	}
	limit, unavailable, tooLarge := int64(maxImageDownload), errImageUnavailable, errImageDownloadLimit
	client := c.image
	switch {
	case req.Method == http.MethodGet && messageResourcePath.MatchString(req.URL.EscapedPath()) && req.URL.Query().Get("type") == "image":
	case req.Method == http.MethodGet && messageResourcePath.MatchString(req.URL.EscapedPath()) && req.URL.Query().Get("type") == "file":
		limit, unavailable, tooLarge = maxFileDownload, errFileUnavailable, errFileDownloadLimit
		client.Timeout = fileDownloadLimit
	case req.Method == http.MethodGet && fileParentPath.MatchString(req.URL.EscapedPath()):
		limit, unavailable, tooLarge = maxMessageBody*2, errFileUnavailable, errFileDownloadLimit
	default:
		return sendWithFinalPostCapture(&c.ordinary, req)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	var rejection error
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		rejection = unavailable
	case resp.ContentLength > limit:
		rejection = tooLarge
	}
	if rejection != nil {
		_ = resp.Body.Close()
		return nil, rejection
	}
	resp.Body = &imageDownloadBody{ReadCloser: resp.Body, remaining: limit, tooLarge: tooLarge}
	return resp, nil
}

type imageDownloadBody struct {
	io.ReadCloser
	remaining int64
	tooLarge  error
}

func (b *imageDownloadBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining == 0 {
		var extra [1]byte
		n, err := b.ReadCloser.Read(extra[:])
		if n != 0 {
			return 0, b.tooLarge
		}
		return 0, err
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.remaining)])
	b.remaining -= int64(n)
	return n, err
}

const followUpMissingImage = "【飞书平台提示：本条消息的正文图片未收到。】"

func (b bot) reportMissingBatchImage(ctx context.Context, key conversation.Key, scope feishuScope, in incoming) {
	if ctx.Err() != nil || b.reply == nil {
		return
	}
	request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
	defer cancel()
	if b.scoped.Authorize(request, feishuIdentity(scope), key) != nil {
		return
	}
	in.replyUUIDSuffix = "\x00follow_up_image_failure"
	if b.reply(request, in, richText("这条消息的正文图片未收到，文字和本批其他消息照常处理。请重新发送图片。")) != nil {
		b.logger.Warn("Feishu batch image notice failed")
	}
}

// Bind the authorized image store even if this conversation did not contain
// images when the turn started. This does not enable image tools.
func (b bot) withFollowUpImages(ctx context.Context, key conversation.Key, scope feishuScope, pending *sync.WaitGroup, opts turnInputOptions) (context.Context, turnInputOptions) {
	images, _ := b.scopedImages(ctx, key, scope)
	ctx = conversation.WithImageStore(ctx, images)
	opts.loadImages = func(ctx context.Context, in incoming) ([]string, error) {
		if images == nil {
			return nil, errImageUnavailable
		}
		if err := b.scoped.Authorize(ctx, feishuIdentity(scope), key); err != nil {
			return nil, err
		}
		request, cancel := context.WithTimeout(ctx, imageRequestLimit)
		defer cancel()
		return b.ingestInboundImages(request, in, images)
	}
	opts.reportImageFailure = func(in incoming) {
		pending.Go(func() { b.reportMissingBatchImage(ctx, key, scope, in) })
	}
	return ctx, opts
}

func (b bot) ingestInboundImages(ctx context.Context, in incoming, images vision.Storage) ([]string, error) {
	keys := []string{in.imageKey}
	if in.postMedia != nil {
		keys = in.postMedia.imageKeys
	}
	if slices.Contains(keys, "") {
		return nil, errImageUnavailable
	}
	if len(keys) > 1 {
		// Bound total work for a batch without changing the single-image wait.
		batch, cancel := context.WithTimeout(ctx, imageRequestLimit)
		defer cancel()
		ctx = batch
	}
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		id, err := b.images.ingest(ctx, in.id, key, images)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if in.hasPostFiles() {
		if in.download != nil {
			_, saved, err := b.scoped.MediaBundle(ctx, in.id, "")
			if err != nil {
				return nil, err
			}
			n := 0
			for part, image := range in.postMedia.isImage {
				if !image {
					continue
				}
				id := ids[n]
				n++
				if slices.ContainsFunc(saved, func(p sqlite.MediaPart) bool {
					return p.Part == part && p.Kind == "image" && p.ImageID != nil && *p.ImageID == id
				}) {
					continue
				}
				err := b.scoped.SaveFeishuMediaPart(ctx, sqlite.MediaPart{MessageKey: in.id, Part: part, Kind: "image", ImageID: &id})
				if err != nil {
					return nil, err
				}
			}
		}
		return ids, nil
	}
	return ids, b.saveInboundImages(ctx, in.id, ids)
}

func (b bot) saveInboundImages(ctx context.Context, message string, ids []string) error {
	parts := make([]sqlite.MediaPart, len(ids))
	for i := range ids {
		parts[i] = sqlite.MediaPart{MessageKey: message, Part: i, Kind: "image", ImageID: &ids[i]}
	}
	err := b.scoped.SaveMedia(ctx, nil, parts)
	if !errors.Is(err, sqlite.ErrConflict) {
		return err
	}
	_, previous, lookupErr := b.scoped.MediaBundle(ctx, message, "")
	if lookupErr != nil {
		return lookupErr
	}
	if len(previous) != len(ids) {
		return err
	}
	for i, part := range previous {
		if part.Kind != "image" || part.ImageID == nil || *part.ImageID != ids[i] {
			return err
		}
	}
	return nil
}
