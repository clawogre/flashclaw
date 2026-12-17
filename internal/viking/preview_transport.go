package viking

import (
	"bytes"
	"errors"
	"io"
	"net/http"
)

const maxPreviewResponseBytes = 64 << 10

var errPreviewTooLarge = errors.New("OpenViking preview response exceeded the byte limit")

type previewRequestKey struct{}

// Limit the decoded response body before the SDK buffers and unmarshals it.
// A truncated response is never passed to the SDK as a valid preview.
func limitPreviewResponse(resp *http.Response, err error) (*http.Response, error) {
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPreviewResponseBytes+1))
	if len(body) > maxPreviewResponseBytes {
		return nil, errPreviewTooLarge
	}
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}
