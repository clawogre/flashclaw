package viking

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"
)

// SDK v0.0.8 serializes typed nil SearchContext options as JSON null. The ov
// CLI omits them, and the server's non-nullable fields (e.g. max_tokens) only
// take their defaults when absent. Keep the SDK responsible for everything
// else, including authentication, routing and response/error decoding.
type searchTransport struct{ base http.RoundTripper }

func sdkHTTPClient() *http.Client {
	return &http.Client{Transport: searchTransport{http.DefaultTransport}, Timeout: 60 * time.Second}
}

func (t searchTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func (t searchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/api/v1/content/read") && req.Context().Value(previewRequestKey{}) == true {
		return limitPreviewResponse(t.base.RoundTrip(req))
	}
	if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/api/v1/search/search") || req.Body == nil {
		return t.base.RoundTrip(req)
	}
	defer req.Body.Close()
	var fields map[string]json.RawMessage
	if err := json.NewDecoder(req.Body).Decode(&fields); err != nil {
		return nil, err
	}
	maps.DeleteFunc(fields, func(_ string, v json.RawMessage) bool { return string(v) == "null" })
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	next := req.Clone(req.Context())
	next.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	next.Body = io.NopCloser(bytes.NewReader(body))
	next.ContentLength = int64(len(body))
	return t.base.RoundTrip(next)
}
