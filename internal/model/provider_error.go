package model

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"flashclaw/internal/tools"
)

// ErrModelNotFound identifies an explicit provider rejection of a model ID.
var ErrModelNotFound = errors.New("provider does not offer the requested model")

type providerOriginalLimitKey struct{}

// WithProviderOriginalLimit supplies the byte limit of the destination's file
// API. It affects only display-only reads, never classification or tracing.
func WithProviderOriginalLimit(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, providerOriginalLimitKey{}, limit)
}

func providerOriginalLimit(ctx context.Context) int {
	const defaultLimit = 30_000_000
	if limit, ok := ctx.Value(providerOriginalLimitKey{}).(int); ok && limit > 0 {
		return min(limit, tools.MaxTelegramUploadBytes)
	}
	return defaultLimit
}

// ReadProviderErrorBody reads at most one byte past the limit so callers can
// distinguish a complete body from an oversized one.
func ReadProviderErrorBody(resp *http.Response, limit int) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err == nil && len(raw) <= limit && resp.ContentLength > int64(len(raw)) {
		err = io.ErrUnexpectedEOF
	}
	return raw, err
}

// Match inline base64 image URLs in provider diagnostics only. Trace payloads
// retain the provider response independently.
var (
	inlineImageDataURL   = regexp.MustCompile(`(?i)\bdata:image/[a-z0-9.+_-]+;base64,[a-z0-9+/=_-]+`)
	diagnosticJSONString = regexp.MustCompile(`"(?:[^"\\\x00-\x1f]|\\(?:["\\/bfnrt]|u[0-9a-fA-F]{4}))*"`)
)

const inlineImageOmitted = "[inline image omitted]"

func redactDiagnosticImages(body string) string {
	if !strings.Contains(body, `\`) {
		return inlineImageDataURL.ReplaceAllString(body, inlineImageOmitted)
	}
	var out strings.Builder
	start := 0
	for _, span := range diagnosticJSONString.FindAllStringIndex(body, -1) {
		out.WriteString(inlineImageDataURL.ReplaceAllString(body[start:span[0]], inlineImageOmitted))
		out.WriteByte('"')
		writeRedactedImageString(&out, body[span[0]+1:span[1]-1])
		out.WriteByte('"')
		start = span[1]
	}
	out.WriteString(inlineImageDataURL.ReplaceAllString(body[start:], inlineImageOmitted))
	return out.String()
}

// Match on decoded string contents, but splice only the image span in the
// original bytes. The URL pattern uses only ASCII: non-ASCII code units and
// non-URL escapes can be represented by a non-word delimiter in this view.
func writeRedactedImageString(out *strings.Builder, raw string) {
	if !strings.Contains(raw, `\`) {
		out.WriteString(inlineImageDataURL.ReplaceAllString(raw, inlineImageOmitted))
		return
	}
	var view strings.Builder
	offsets := make([]int, 0, len(raw)+1)
	for i := 0; i < len(raw); {
		offsets = append(offsets, i)
		if raw[i] != '\\' {
			view.WriteByte(raw[i])
			i++
			continue
		}
		switch raw[i+1] { // the quoted-string scanner guarantees a valid escape
		case 'u':
			code, _ := strconv.ParseUint(raw[i+2:i+6], 16, 16)
			if code < utf8.RuneSelf {
				view.WriteByte(byte(code))
			} else {
				view.WriteByte(' ')
			}
			i += 6
		case '/':
			view.WriteByte('/')
			i += 2
		default:
			view.WriteByte(' ')
			i += 2
		}
	}
	offsets = append(offsets, len(raw))
	start := 0
	for _, match := range inlineImageDataURL.FindAllStringIndex(view.String(), -1) {
		out.WriteString(raw[start:offsets[match[0]]])
		out.WriteString(inlineImageOmitted)
		start = offsets[match[1]]
	}
	out.WriteString(raw[start:])
}

// ProviderOriginalState distinguishes absent text from an incomplete response.
type ProviderOriginalState uint8

const (
	ProviderOriginalUnknown ProviderOriginalState = iota // not a provider response
	ProviderOriginalAbsent
	ProviderOriginalComplete
	ProviderOriginalIncomplete
	ProviderOriginalTooLarge
	ProviderOriginalExceedsDeliveryLimit
	ProviderOriginalNotText
)

type providerFailure struct {
	cause    error
	local    error
	original string
	state    ProviderOriginalState
}

func (e *providerFailure) Error() string { return e.cause.Error() }
func (e *providerFailure) Unwrap() error { return e.cause }

// ProviderOriginal is display-only. Never use it for logs or traces.
func ProviderOriginal(err error) (string, ProviderOriginalState) {
	if failure, ok := errors.AsType[*providerFailure](err); ok {
		return failure.original, failure.state
	}
	return "", ProviderOriginalUnknown
}

// ProviderLocalError gets the local error separately from any provider body or
// stream envelope that was attached to the log diagnostic.
func ProviderLocalError(err error) error {
	if failure, ok := errors.AsType[*providerFailure](err); ok {
		return failure.local
	}
	return err
}

// WrapProviderError adds local context without losing the separately carried
// display text or exposing a log-only provider body as a local error.
func WrapProviderError(err error, wrap func(error) error) error {
	if failure, ok := err.(*providerFailure); ok {
		wrapped := *failure
		wrapped.cause = wrap(failure.cause)
		wrapped.local = wrap(failure.local)
		return &wrapped
	}
	return wrap(err)
}

// WithProviderStreamOriginal carries a decoded stream message, not the frame.
// Valid UTF-8 control characters can be preserved in a TXT attachment.
func WithProviderStreamOriginal(cause error, message string, limit int) error {
	return withProviderOriginalText(cause, cause, message, nil, limit, utf8.ValidString)
}

// WithProviderOriginal carries exact text for display without changing logs.
func WithProviderOriginal(cause error, body string, readErr error, limit int) error {
	return withProviderOriginal(cause, cause, body, readErr, limit)
}

// WithProviderDiagnostic preserves the existing log diagnostic and the
// classification, with the exact response carried separately for display.
func WithProviderDiagnostic(cause error, body string, readErr error, limit int) error {
	return withProviderOriginal(providerLogDiagnostic(cause, body, readErr, limit), cause, body, readErr, limit)
}

// WithProviderEventDiagnostic uses only the decoded error message for display;
// the event envelope retains its existing diagnostic behavior.
func WithProviderEventDiagnostic(cause error, event, message string, limit int) error {
	logError := providerLogDiagnostic(cause, event, nil, limit)
	if len(event) > limit {
		return &providerFailure{cause: logError, local: cause, state: ProviderOriginalTooLarge}
	}
	return withProviderOriginalText(logError, cause, message, nil, limit, utf8.ValidString)
}

func providerLogDiagnostic(cause error, body string, readErr error, limit int) error {
	switch {
	case readErr != nil:
		return fmt.Errorf("%w: provider diagnostic omitted (incomplete read)", cause)
	case len(body) > limit:
		return fmt.Errorf("%w: provider diagnostic omitted (size limit)", cause)
	case !isDiagnosticText(body):
		return fmt.Errorf("%w: provider diagnostic omitted (invalid UTF-8 or binary data)", cause)
	case body == "":
		return cause
	default:
		return fmt.Errorf("%w: %s", cause, redactDiagnosticImages(body))
	}
}

func withProviderOriginal(cause, local error, body string, readErr error, limit int) error {
	return withProviderOriginalText(cause, local, body, readErr, limit, isDiagnosticText)
}

func withProviderOriginalText(cause, local error, body string, readErr error, limit int, valid func(string) bool) error {
	failure := &providerFailure{cause: cause, local: local}
	switch {
	case len(body) > limit:
		failure.state = ProviderOriginalTooLarge
	case readErr != nil:
		failure.state = ProviderOriginalIncomplete
	case body == "":
		failure.state = ProviderOriginalAbsent
	case !valid(body):
		failure.state = ProviderOriginalNotText
	default:
		failure.state, failure.original = ProviderOriginalComplete, body
	}
	return failure
}

func isDiagnosticText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return false
		}
	}
	return true
}
