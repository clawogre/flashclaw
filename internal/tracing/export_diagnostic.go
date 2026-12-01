package tracing

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

type exportAttemptKey struct{}

type exportDiagnostic struct {
	reason     string
	httpStatus int
}

// exportHTTPTransport observes only numeric status codes. The exporter still
// receives the same responses and errors and decides whether a batch failed.
type exportHTTPTransport struct{ transport http.RoundTripper }

func (t exportHTTPTransport) base() http.RoundTripper {
	if t.transport == nil {
		return http.DefaultTransport
	}
	return t.transport
}

func (t exportHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status, _ := req.Context().Value(exportAttemptKey{}).(*int)
	if status != nil {
		*status = 0 // A later transport attempt must not keep a stale response.
	}
	resp, err := t.base().RoundTrip(req)
	if status != nil && err == nil && resp != nil {
		*status = resp.StatusCode
	}
	return resp, err
}

func (t exportHTTPTransport) CloseIdleConnections() {
	if closer, ok := t.base().(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// Keep net/http's legacy cancellation hook for transports that still use it.
func (t exportHTTPTransport) CancelRequest(req *http.Request) {
	if canceler, ok := t.base().(interface{ CancelRequest(*http.Request) }); ok {
		canceler.CancelRequest(req)
	}
}

func classifyExportFailure(err error, status int) exportDiagnostic {
	var network *url.Error
	switch {
	case status >= 300 && status <= 599:
		return exportDiagnostic{reason: "http_error", httpStatus: status}
	case errors.Is(err, context.DeadlineExceeded), exportTimedOut(err):
		return exportDiagnostic{reason: "timeout"}
	case errors.Is(err, context.Canceled):
		return exportDiagnostic{reason: "canceled"}
	case errors.As(err, &network):
		return exportDiagnostic{reason: "network_error"}
	default:
		return exportDiagnostic{reason: "unknown"}
	}
}

// A URL error can report Timeout false while a deeper transport error timed out.
func exportTimedOut(err error) bool {
	for err != nil {
		if timeout, ok := err.(interface{ Timeout() bool }); ok && timeout.Timeout() {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				if exportTimedOut(cause) {
					return true
				}
			}
			return false
		}
		err = errors.Unwrap(err)
	}
	return false
}
