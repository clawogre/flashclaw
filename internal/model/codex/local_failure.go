package codex

import (
	"errors"
	"regexp"
	"strings"
)

// ErrLocalProxyUpstreamModelRateLimited means an X Proxy failure event explicitly
// reported upstream model rate limiting. It does not describe the HTTP status
// of the client request to X Proxy.
var ErrLocalProxyUpstreamModelRateLimited = errors.New("upstream model rate limited via x-proxy")

var (
	upstream429  = regexp.MustCompile(`(?i)\b(?:http(?:/\d(?:\.\d)?)?(?:\s+status(?:\s+code)?)?|status(?:\s+code)?)\s*[:=]?\s*429\b`)
	upstream2004 = regexp.MustCompile(`(?:^|[^0-9-])-2004(?:[^0-9]|$)`)
)

type localProxyFailure struct {
	cause   error
	text    string
	limited bool
}

// Keep the display-only decoded error separate from existing logging/tracing.
func (e *localProxyFailure) Error() string { return e.cause.Error() }
func (e *localProxyFailure) Unwrap() error { return e.cause }
func (e *localProxyFailure) Is(target error) bool {
	return target == ErrLocalProxyUpstreamModelRateLimited && e.limited
}

// LocalProxyFailureText returns the exact error message text received in a
// parsed failure event, not the whole SSE frame or a synthesized explanation.
func LocalProxyFailureText(err error) (string, bool) {
	if failure, ok := errors.AsType[*localProxyFailure](err); ok {
		return failure.text, failure.text != ""
	}
	return "", false
}

func localProxyFailed(cause error, event streamEvent) error {
	text := event.Response.Error.Message
	if text == "" {
		text = event.Error.Message
	}
	if text == "" {
		text = event.Message
	}
	if text == "" {
		return cause
	}
	lower := strings.ToLower(text)
	limited := upstream429.MatchString(text) && upstream2004.MatchString(text) &&
		(strings.Contains(lower, "model qpm/tpm rate limited") || strings.Contains(lower, "model qpm rate limited") || strings.Contains(lower, "model tpm rate limited"))
	return &localProxyFailure{cause: cause, text: text, limited: limited}
}
