package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

const (
	resourceWholeLimit = 100_000_000 // Feishu's threshold for un-ranged resources.
	resourceRangeSize  = 32_000_000  // Feishu's per-request range limit.
	resourceIdleLimit  = 30 * time.Second
)

var (
	errResourceNeedsRange  = errors.New("resource requires ranged download (234037)")
	errResourceUnsupported = errors.New("unsupported resource type (234043)")
	errResourceIdle        = errors.New("resource transfer stalled")
	errResourceRange       = errors.New("invalid Feishu resource content range")
	resourceContentRange   = regexp.MustCompile(`^bytes ([0-9]+)-([0-9]+)/([0-9]+)$`)
)

// A request expires only while waiting for headers or a body read. Local disk
// writes and the total transfer time do not consume its idle budget.
func resourceWait[T any](ctx context.Context, cancel context.CancelCauseFunc, idle time.Duration, op func() (T, error)) (T, error) {
	timer := time.AfterFunc(idle, func() { cancel(errResourceIdle) })
	result, err := op()
	if !timer.Stop() {
		cancel(errResourceIdle)
	}
	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	return result, err
}

type resourceBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   time.Duration
}

func (b *resourceBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return resourceWait(b.ctx, b.cancel, b.idle, func() (int, error) {
		for {
			if err := context.Cause(b.ctx); err != nil {
				return 0, err
			}
			n, err := b.ReadCloser.Read(p)
			if n != 0 || err != nil {
				return n, err
			}
		}
	})
}

func (b *resourceBody) Close() error {
	b.cancel(nil)
	return b.ReadCloser.Close()
}

func (f *fileIngress) openExtendedResource(ctx context.Context, part extendedPart, rangeHeader string) (*http.Response, error) {
	if err := f.ensureFileToken(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(context.WithValue(ctx, extendedResourceKey{}, true))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		f.baseURL+"/open-apis/im/v1/messages/"+part.source+"/resources/"+part.key+"?type="+part.kind, nil)
	if err != nil {
		cancel(nil)
		return nil, errFileUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Accept-Encoding", "identity")
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	idle := resourceIdleLimit
	if f.resourceIdle > 0 {
		idle = f.resourceIdle
	}
	resp, err := resourceWait(ctx, cancel, idle, func() (*http.Response, error) { return f.http.Do(req) })
	if err != nil {
		cancel(nil)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, err
	}
	resp.Body = &resourceBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, idle: idle}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	isError := (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent) ||
		(mediaType == "application/json" && resp.Header.Get("Content-Disposition") == "")
	if isError {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			f.token = ""
		}
		code := resourceErrorCode(ctx, resp)
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		switch code {
		case 234037:
			return nil, errResourceNeedsRange
		case 234043:
			return nil, errResourceUnsupported
		default:
			return nil, errFileUnavailable
		}
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		_ = resp.Body.Close()
		return nil, errFileUnavailable
	}
	return resp, nil
}

// Log the numeric API code only, not the body, resource key or URL.
func resourceErrorCode(ctx context.Context, resp *http.Response) int {
	var api struct{ Code int }
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&api) == nil && api.Code != 0 {
		servicelog.Debug(ctx, "Feishu resource API error", zap.Int("feishu_api_code", api.Code), zap.Int("http_status", resp.StatusCode))
		return api.Code
	}
	return 0
}

// rangedResource exposes contiguous, verified ranges as one stream. The save
// path only publishes the staged file after its exact aggregate length matches.
type rangedResource struct {
	open                func(string) (*http.Response, error)
	body                io.ReadCloser
	total, offset, left int64
}

func (r *rangedResource) next() error {
	length := int64(resourceRangeSize)
	if r.total != 0 {
		length = min(length, r.total-r.offset)
	}
	resp, err := r.open(fmt.Sprintf("bytes=%d-%d", r.offset, r.offset+length-1))
	if err != nil {
		return err
	}
	match := resourceContentRange.FindStringSubmatch(resp.Header.Get("Content-Range"))
	if resp.StatusCode == http.StatusPartialContent && match != nil {
		first, firstErr := strconv.ParseInt(match[1], 10, 64)
		last, lastErr := strconv.ParseInt(match[2], 10, 64)
		total, totalErr := strconv.ParseInt(match[3], 10, 64)
		if firstErr == nil && lastErr == nil && totalErr == nil && first == r.offset && total > first &&
			(r.total == 0 || r.total == total) && last == first+min(length, total-first)-1 &&
			(resp.ContentLength == -1 || resp.ContentLength == last-first+1) {
			r.total, r.left, r.body = total, last-first+1, resp.Body
			return nil
		}
	}
	_ = resp.Body.Close()
	return errResourceRange
}

func (r *rangedResource) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.body == nil {
		if r.offset == r.total {
			return 0, io.EOF
		}
		if err := r.next(); err != nil {
			return 0, err
		}
	}
	n, err := r.body.Read(p[:min(int64(len(p)), r.left)])
	r.left -= int64(n)
	r.offset += int64(n)
	if err == io.EOF {
		_ = r.Close()
		if r.left != 0 {
			return n, io.ErrUnexpectedEOF
		}
		return n, nil
	}
	if err != nil || r.left != 0 {
		return n, err
	}
	// Detect an oversized chunk even when it had no Content-Length.
	var extra [1]byte
	got, err := io.ReadFull(r.body, extra[:])
	_ = r.Close()
	if got != 0 {
		return n, errResourceRange
	}
	if err == io.EOF {
		err = nil
	}
	return n, err
}

func (r *rangedResource) Close() error {
	if r.body == nil {
		return nil
	}
	err := r.body.Close()
	r.body = nil
	return err
}

func (b bot) downloadExtendedResource(ctx context.Context, part extendedPart, save func(string, io.Reader, int64) (string, error)) (string, error) {
	if !messageID.MatchString(part.source) || !fileKeyPattern.MatchString(part.key) || (part.kind != "file" && part.kind != "image") {
		return "", errFileUnavailable
	}
	wait, cancel := context.WithTimeout(ctx, fileRequestLimit)
	defer cancel()
	select {
	case b.files.slots <- struct{}{}:
		defer func() { <-b.files.slots }()
	case <-wait.Done():
		return "", wait.Err()
	}
	open := func(header string) (*http.Response, error) { return b.files.openExtendedResource(ctx, part, header) }
	resp, err := open("")
	if err == nil {
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" || resp.ContentLength >= resourceWholeLimit {
			_ = resp.Body.Close()
			return "", errResourceRange
		}
		defer resp.Body.Close()
		body := &imageDownloadBody{ReadCloser: resp.Body, remaining: resourceWholeLimit - 1, tooLarge: errResourceNeedsRange}
		return save(part.name, body, resp.ContentLength)
	}
	if part.kind != "file" || !errors.Is(err, errResourceNeedsRange) {
		return "", err
	}
	reader := &rangedResource{open: open}
	if err := reader.next(); err != nil {
		return "", err
	}
	defer reader.Close()
	return save(part.name, reader, reader.total)
}
