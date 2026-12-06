package codex

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
)

type inferenceRequestError struct {
	cause  error
	reason string
}

func (e *inferenceRequestError) Error() string {
	return "send Codex inference request: " + e.cause.Error()
}

func (e *inferenceRequestError) Unwrap() error { return e.cause }

// RequestFailureReason returns a fixed label for an inference request failure
// without a response. The label describes the observed error.
func RequestFailureReason(err error) string {
	var request *inferenceRequestError
	if errors.As(err, &request) {
		return request.reason
	}
	return ""
}

func classifyRequestFailure(err error) string {
	var transport *transportError
	if errors.As(err, &transport) && transport.construction {
		return "request_construction"
	}
	// Client.Do wraps request failures in url.Error, whose Timeout method
	// only checks its immediate cause.
	var requestURL *url.Error
	if errors.As(err, &requestURL) {
		err = requestURL.Err
	}
	var network net.Error
	var dns *net.DNSError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded),
		errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &dns):
		return "dns"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case errors.Is(err, net.ErrClosed), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.ECONNABORTED), errors.Is(err, syscall.EPIPE):
		return "connection_closed"
	default:
		return "unknown"
	}
}
