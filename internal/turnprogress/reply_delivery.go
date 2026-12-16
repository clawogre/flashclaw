package turnprogress

import (
	"bytes"
	"io"
	"net/http"
	"sync"
	"unicode/utf8"
)

// ReplyDeliveryError separates the delivery verdict and exact platform error
// from the local diagnostic. Original is for the authorized chat, not logs.
type ReplyDeliveryError struct {
	Outcome  string
	Original string
	Cause    error
}

func (e *ReplyDeliveryError) Error() string { return "final reply delivery: " + e.Outcome }
func (e *ReplyDeliveryError) Unwrap() error { return e.Cause }

// ReplyResponse retains only the current final send's response for diagnosis.
// Complete is false if reading stopped before the complete body was available.
type ReplyResponse struct {
	mu       sync.Mutex
	status   int
	body     string
	complete bool
}

func (r *ReplyResponse) Capture(resp *http.Response) (*http.Response, error) {
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	r.Record(resp.StatusCode, data, err == nil)
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

// Record uses bytes already read by the transport. Incomplete data is never
// kept as the original error.
func (r *ReplyResponse) Record(status int, data []byte, complete bool) {
	r.mu.Lock()
	r.status, r.complete, r.body = status, complete && utf8.Valid(data), ""
	if r.complete {
		r.body = string(data)
	}
	r.mu.Unlock()
}

func (r *ReplyResponse) Result() (status int, body string, complete bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status, r.body, r.complete
}
