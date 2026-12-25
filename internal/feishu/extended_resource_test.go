package feishu

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type resourceTestBody struct {
	ctx       context.Context
	remaining int
	delay     time.Duration
}

func (r *resourceTestBody) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	timer := time.NewTimer(r.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
	p[0] = 'x'
	r.remaining--
	return 1, nil
}

func TestFeishuExtendedResourceIdle(t *testing.T) {
	const idle = 500 * time.Millisecond
	files := newFileIngress(fixtureConfig, "https://feishu.example.invalid", newImageBoundHTTPClient(imageTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/wait_headers") {
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		count, delay := 8, 90*time.Millisecond
		if strings.HasSuffix(req.URL.Path, "/wait_body") {
			count, delay = 1, time.Hour
		}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(count),
			Body: io.NopCloser(&resourceTestBody{ctx: req.Context(), remaining: count, delay: delay})}, nil
	})))
	files.resourceIdle = idle
	files.token, files.tokenExpiry = "fixture", time.Now().Add(time.Hour)
	b := bot{files: files}
	save := func(_ string, r io.Reader, _ int64) (string, error) {
		data, err := io.ReadAll(r)
		return string(data), err
	}
	for _, key := range []string{"wait_headers", "wait_body"} {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		_, err := b.downloadExtendedResource(ctx, extendedPart{source: "om_fixture", key: key, kind: "file"}, save)
		require.ErrorIs(t, err, errResourceIdle)
		assert.Empty(t, files.slots)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	got, err := b.downloadExtendedResource(ctx, extendedPart{source: "om_fixture", key: "progress", kind: "file"}, save)
	require.NoError(t, err)
	assert.Equal(t, "xxxxxxxx", got, "steady progress may exceed the idle timeout in total")
}

func TestFeishuExtendedResourceRangeValidation(t *testing.T) {
	for _, tc := range []struct {
		name, contentRange string
		length             int64
	}{
		{name: "missing header", length: resourceRangeSize},
		{name: "gap", contentRange: "bytes 1-32000000/600000000", length: resourceRangeSize},
		{name: "wrong length", contentRange: "bytes 0-31999999/600000000", length: 3},
		{name: "changed total", contentRange: "bytes 32000000-63999999/600000001", length: resourceRangeSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rangedResource{open: func(_ string) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: tc.length, Header: http.Header{"Content-Range": {tc.contentRange}}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}}
			if tc.name == "changed total" {
				r.total, r.offset = 600_000_000, resourceRangeSize
			}
			require.ErrorIs(t, r.next(), errResourceRange)
			assert.Nil(t, r.body)
		})
	}
	// An unknown-length chunk still cannot contain bytes outside its range.
	r := rangedResource{open: func(header string) (*http.Response, error) {
		assert.Equal(t, fmt.Sprintf("bytes=0-%d", resourceRangeSize-1), header)
		return &http.Response{StatusCode: http.StatusPartialContent, ContentLength: -1, Header: http.Header{"Content-Range": {"bytes 0-1/2"}}, Body: io.NopCloser(strings.NewReader("abc"))}, nil
	}}
	require.NoError(t, r.next())
	_, err := io.Copy(io.Discard, &r)
	require.ErrorIs(t, err, errResourceRange)
}
