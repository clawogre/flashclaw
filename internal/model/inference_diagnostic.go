package model

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"syscall"
	"time"
)

type InferenceStage string

const (
	InferenceRequest  InferenceStage = "request"
	InferenceHTTP     InferenceStage = "http_status"
	InferenceBody     InferenceStage = "read_response"
	InferenceStream   InferenceStage = "stream"
	InferenceValidate InferenceStage = "validate_response"
)

type InferenceProblem string

const (
	InferenceNotBuilt        InferenceProblem = "request_construction"
	InferenceTimeout         InferenceProblem = "timeout"
	InferenceDNS             InferenceProblem = "dns"
	InferenceReadInterrupted InferenceProblem = "read_interrupted"
	InferenceWrongMedia      InferenceProblem = "unexpected_media_type"
	InferenceMalformed       InferenceProblem = "malformed_response"
	InferenceEmpty           InferenceProblem = "empty_response"
	InferenceNoTerminal      InferenceProblem = "missing_terminal"
	InferenceExplicitFailure InferenceProblem = "provider_failure"
	InferenceReadLimit       InferenceProblem = "response_size_limit"
)

// InferenceDiagnostic is local to one request. It carries observed
// facts independently of tracing and never retains wire text or headers.
type InferenceDiagnostic struct {
	Stage        InferenceStage
	Problem      InferenceProblem
	Status       int
	ReceivedBody bool
	Elapsed      time.Duration
	terminal     string
	started      time.Time
}

func BeginInferenceDiagnostic() *InferenceDiagnostic {
	return &InferenceDiagnostic{Stage: InferenceRequest, started: time.Now()}
}

func (d *InferenceDiagnostic) Response(resp *http.Response, streaming bool) {
	d.Status = resp.StatusCode
	switch {
	case resp.StatusCode != http.StatusOK:
		d.Stage = InferenceHTTP
	case streaming:
		d.Stage = InferenceStream
	default:
		d.Stage = InferenceBody
	}
}

func (d *InferenceDiagnostic) Mark(problem InferenceProblem) {
	if d != nil {
		d.Problem = problem
	}
}

// ObserveTerminal permits only protocol markers, never a provider's arbitrary
// error message, finish reason, or event name.
func (d *InferenceDiagnostic) ObserveTerminal(event string) {
	if d == nil {
		return
	}
	switch event {
	case "response.completed", "response.failed", "response.incomplete", "response.cancelled", "message_stop", "finishReason":
		d.terminal = event
	}
}

func (d InferenceDiagnostic) Terminal() string { return d.terminal }

func (d *InferenceDiagnostic) TrackBody(body io.Reader) io.Reader {
	if d == nil {
		return body
	}
	return inferenceBody{body, d}
}

type inferenceBody struct {
	body io.Reader
	d    *InferenceDiagnostic
}

func (r inferenceBody) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.d.ObserveBody(n)
	return n, err
}

func (d *InferenceDiagnostic) ObserveBody(n int) {
	if d != nil && n > 0 {
		d.ReceivedBody = true
	}
}

func (d *InferenceDiagnostic) ReadError(err error) {
	switch {
	case errors.Is(err, bufio.ErrTooLong):
		d.Mark(InferenceReadLimit)
	case InferenceTransportReason(err) == "timeout":
		d.Mark(InferenceTimeout)
	default:
		d.Mark(InferenceReadInterrupted)
	}
}

func (d *InferenceDiagnostic) EndStream() {
	if d != nil {
		if d.ReceivedBody {
			d.Problem = InferenceNoTerminal
		} else {
			d.Problem = InferenceEmpty
		}
	}
}

type inferenceDiagnosticError struct {
	cause error
	info  InferenceDiagnostic
}

func (e *inferenceDiagnosticError) Error() string { return e.cause.Error() }

func (e *inferenceDiagnosticError) Unwrap() error { return e.cause }

// Wrap preserves caller cancellation. A transport returning context.Canceled
// while the caller is still active is itself an observed interruption.
func (d *InferenceDiagnostic) Wrap(caller context.Context, err error) error {
	if d == nil || err == nil || caller.Err() == context.Canceled && errors.Is(err, context.Canceled) {
		return err
	}
	info := *d
	info.Elapsed = time.Since(info.started)
	if info.Stage == InferenceRequest && info.Problem == "" {
		switch InferenceTransportReason(err) {
		case "timeout":
			info.Problem = InferenceTimeout
		case "dns":
			info.Problem = InferenceDNS
		case "connection_closed", "eof", "canceled":
			info.Problem = InferenceReadInterrupted
		}
	} else if (info.Stage == InferenceStream || info.Stage == InferenceBody) && errors.Is(err, context.DeadlineExceeded) {
		info.Problem = InferenceTimeout
	}
	return &inferenceDiagnosticError{cause: err, info: info}
}

func InferenceFailureDiagnostic(err error) (InferenceDiagnostic, bool) {
	if failure, ok := errors.AsType[*inferenceDiagnosticError](err); ok {
		return failure.info, true
	}
	return InferenceDiagnostic{}, false
}

type inferenceTransportError struct {
	message string
	reason  string
}

func (e *inferenceTransportError) Error() string { return e.message }

// RedactedInferenceTransportError keeps a fixed local message and the observed
// failure class, not the transport error (which can include credentials).
func RedactedInferenceTransportError(message string, err error) error {
	return &inferenceTransportError{message: message, reason: InferenceTransportReason(err)}
}

// InferenceTransportReason classifies typed errors without inspecting text.
func InferenceTransportReason(err error) string {
	if e, ok := errors.AsType[*inferenceTransportError](err); ok {
		return e.reason
	}
	if e, ok := errors.AsType[*url.Error](err); ok {
		err = e.Err
	}
	network, isNetwork := errors.AsType[net.Error](err)
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded), isNetwork && network.Timeout():
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "dns"
	}
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case errors.Is(err, net.ErrClosed), errors.Is(err, syscall.ECONNRESET),
		errors.Is(err, syscall.ECONNABORTED), errors.Is(err, syscall.EPIPE):
		return "connection_closed"
	default:
		return "unknown"
	}
}
