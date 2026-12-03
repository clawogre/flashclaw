package model

import (
	"fmt"
	"io"
	"net/http"
	"unicode"
	"unicode/utf8"
)

// ReadProviderErrorBody reads at most one byte past the limit so callers can
// distinguish a complete body from an oversized one.
func ReadProviderErrorBody(resp *http.Response, limit int) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err == nil && len(raw) <= limit && resp.ContentLength > int64(len(raw)) {
		err = io.ErrUnexpectedEOF
	}
	return raw, err
}

// WithProviderDiagnostic preserves the classified failure and a complete text
// diagnostic. The read error itself may carry transport details.
func WithProviderDiagnostic(cause error, body string, readErr error, limit int, rejectEcho func(string) error, scrub func(string) string) error {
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
		return fmt.Errorf("%w: %s", cause, scrub(body))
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
