package feishu

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/tools"
	"flashclaw/internal/vision"
)

const (
	maxImageDownload   = 16 << 20
	sdkRequestTimeout  = 15 * time.Second
	imageRequestLimit  = 15 * time.Second
	imageFailureNotice = "无法读取这张图片。请重新发送一张清晰的静态图片（JPEG、PNG、GIF 或 WebP，最大 16 MiB）。"
)

var (
	imageKeyPattern       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	imageResourcePath     = regexp.MustCompile(`^/open-apis/im/v1/messages/om_[A-Za-z0-9]{1,128}/resources/[A-Za-z0-9_-]{1,128}$`)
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

// scopedImages returns the bound catalog or opens the legacy chat catalog.
func (b bot) scopedImages(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope, allowMissing bool) (vision.Storage, string, error) {
	if b.scoped != nil {
		if err := b.scoped.Authorize(ctx, feishuIdentity(scope), key); err != nil {
			return nil, "", err
		}
		return b.scoped.Images, b.scoped.Media.Name(), nil
	}
	catalog, dirName, err := b.history.writer.FeishuImageCatalog(ctx, key, scope)
	if err != nil {
		return nil, "", err
	}
	root := filepath.Join(b.imageRoot, dirName)
	err = checkImageDirectories(root)
	if err != nil && (!allowMissing || !errors.Is(err, os.ErrNotExist)) {
		return nil, "", err
	}
	return vision.NewStore(root, catalog), root, err
}

func (b bot) warnImageReplay(err error) {
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		b.logger.Warn("Feishu image replay unavailable")
	}
}

func (b bot) imageImportWorkspace(ctx context.Context, scope sqlite.FeishuScope) string {
	if b.registry != nil && (b.scoped != nil || filepath.IsAbs(b.imageRoot)) && allowsScope(b.cfg, scope) && b.authorizes(scope) {
		return b.registry.Workspace()
	}
	return ""
}

func (b bot) bindImageImport(ctx context.Context, scope sqlite.FeishuScope, key conversation.Key, images vision.Storage, workspace, root string, claimed func() bool) context.Context {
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
		if b.scoped != nil {
			return nil
		}
		if err := checkImageDirectories(root); err != nil && !errors.Is(err, os.ErrNotExist) {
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
	return tools.WithScopedImageImport(ctx, images, workspace, authorize, func(ctx context.Context) error {
		if err := authorize(ctx); err != nil {
			return err
		}
		if b.scoped != nil {
			return nil
		}
		return prepareImageDirectory(ctx, root)
	})
}

func (i *imageIngress) ingest(ctx context.Context, in incoming, root string, images vision.Storage) (string, error) {
	if i == nil || in.imageKey == "" {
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
	req := larkim.NewGetMessageResourceReqBuilder().MessageId(in.id).FileKey(in.imageKey).Type("image").Build()
	resp, err := i.api.Im.MessageResource.Get(request, req, larkcore.WithFileDownload())
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK || resp.File == nil {
		return "", errImageUnavailable
	}
	if root != "" {
		if err := prepareImageDirectory(ctx, root); err != nil {
			return "", errImageUnavailable
		}
	}
	id, err := images.Put(ctx, resp.File)
	if err != nil {
		return "", errImageUnavailable
	}
	return id, nil
}

// A missing scoped directory is normal until the first image is saved.
func checkImageDirectories(root string) error {
	for _, dir := range []string{filepath.Dir(root), root} {
		if err := checkImageDirectory(dir); err != nil {
			return err
		}
	}
	return nil
}

func checkImageDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errImageUnavailable
	}
	return nil
}

func prepareImageDirectory(ctx context.Context, root string) error {
	for _, dir := range []string{filepath.Dir(root), root} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return errImageUnavailable
		}
		if err := checkImageDirectory(dir); err != nil {
			return err
		}
		parent, err := os.Open(filepath.Dir(dir))
		if err != nil {
			return err
		}
		if err := errors.Join(parent.Sync(), parent.Close()); err != nil {
			return err
		}
	}
	return nil
}

// The SDK reads RawBody eagerly. Apply the limit before handing it a body.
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
	if req.Method != http.MethodGet || !imageResourcePath.MatchString(req.URL.EscapedPath()) || req.URL.Query().Get("type") != "image" {
		return c.ordinary.Do(req)
	}
	resp, err := c.image.Do(req)
	if err != nil {
		return nil, err
	}
	var rejection error
	switch {
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		rejection = errImageUnavailable
	case resp.ContentLength > maxImageDownload:
		rejection = errImageDownloadLimit
	}
	if rejection != nil {
		_ = resp.Body.Close() // The response is unusable and the rejection takes precedence.
		return nil, rejection
	}
	resp.Body = &imageDownloadBody{ReadCloser: resp.Body, remaining: maxImageDownload}
	return resp, nil
}

type imageDownloadBody struct {
	io.ReadCloser
	remaining int64
}

func (b *imageDownloadBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining == 0 {
		var extra [1]byte
		n, err := b.ReadCloser.Read(extra[:])
		if n != 0 {
			return 0, errImageDownloadLimit
		}
		return 0, err
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.remaining)])
	b.remaining -= int64(n)
	return n, err
}

func (b bot) saveInboundImage(ctx context.Context, message, id string) error {
	err := b.scoped.SaveMedia(ctx, nil, []single.MediaPart{{MessageKey: message, Kind: "image", ImageID: &id}})
	if !errors.Is(err, single.ErrConflict) {
		return err
	}
	_, parts, lookupErr := b.scoped.MediaBundle(ctx, message, "")
	if lookupErr != nil {
		return lookupErr
	}
	if len(parts) == 1 && parts[0].ImageID != nil && *parts[0].ImageID == id {
		return nil
	}
	return err
}
