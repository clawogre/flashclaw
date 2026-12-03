package model

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"unicode"
	"unicode/utf8"
)

// ErrModelNotFound identifies an explicit provider rejection of a model ID.
var ErrModelNotFound = errors.New("provider does not offer the requested model")

// ReadProviderErrorBody reads at most one byte past the limit so callers can
// distinguish a complete body from an oversized one.
func ReadProviderErrorBody(resp *http.Response, limit int) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err == nil && len(raw) <= limit && resp.ContentLength > int64(len(raw)) {
		err = io.ErrUnexpectedEOF
	}
	return raw, err
}

// Match literal inline base64 image URLs in provider diagnostics. Trace payloads
// retain the provider response independently.
var inlineImageDataURL = regexp.MustCompile(`(?i)\bdata:image/[a-z0-9.+_-]+;base64,[a-z0-9+/=_-]+`)

// WithProviderDiagnostic preserves the classified failure and complete text,
// with inline image data omitted. The read error may carry transport details.
func WithProviderDiagnostic(cause error, body string, readErr error, limit int, rejectEcho func(string) error) error {
	switch {
	case readErr != nil:
		return fmt.Errorf("%w: provider diagnostic omitted (incomplete read)", cause)
	case len(body) > limit:
		return fmt.Errorf("%w: provider diagnostic omitted (size limit)", cause)
	case !isDiagnosticText(body):
		return fmt.Errorf("%w: provider diagnostic omitted (invalid UTF-8 or binary data)", cause)
	case body == "":
		return cause
	case rejectEcho != nil && rejectEcho(body) != nil:
		return fmt.Errorf("%w: provider diagnostic omitted (model response included image input data)", cause)
	default:
		return fmt.Errorf("%w: %s", cause, inlineImageDataURL.ReplaceAllString(body, "[inline image omitted]"))
	}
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
