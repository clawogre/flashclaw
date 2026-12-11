package model

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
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

// WithProviderDiagnostic preserves the classified failure and complete text,
// with inline image data omitted. The read error may carry transport details.
func WithProviderDiagnostic(cause error, body string, readErr error, limit int) error {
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
