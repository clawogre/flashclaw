package codex

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"regexp"
	"slices"
	"strings"
)

// ErrLocalProxyUpstreamModelRateLimited means an X Proxy failure event explicitly
// reported upstream model rate limiting. It does not describe the HTTP status
// of the client request to X Proxy.
var ErrLocalProxyUpstreamModelRateLimited = errors.New("upstream model rate limited via x-proxy")

var (
	upstream429       = regexp.MustCompile(`(?i)\b(?:http(?:/\d(?:\.\d)?)?(?:\s+status(?:\s+code)?)?|status(?:\s+code)?)\s*[:=]?\s*429\b`)
	upstream429Header = regexp.MustCompile(`(?i)^(?:upstream\s+|上游\s*)?(?:http(?:/\d(?:\.\d)?)?(?:\s+status(?:\s+code)?)?|status(?:\s+code)?)\s*[:=]?\s*429\s*:?$`)
	upstream2004      = regexp.MustCompile(`(?:^|[^0-9-])-2004(?:[^0-9]|$)`)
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

func streamFailureMessage(event streamEvent) string {
	text := event.Response.Error.Message
	if text == "" {
		text = event.Error.Message
	}
	if text == "" {
		text = event.Message
	}
	return text
}

func localProxyFailed(cause error, event streamEvent) error {
	text := streamFailureMessage(event)
	if text == "" {
		return cause
	}
	return &localProxyFailure{cause: cause, text: text, limited: explicitUpstreamRateLimit(event.Type, text)}
}

func modelRateLimitMessage(text string) bool {
	text = strings.ToLower(text)
	return strings.Contains(text, "model qpm/tpm rate limited") ||
		strings.Contains(text, "model qpm rate limited") || strings.Contains(text, "model tpm rate limited")
}

func explicitUpstreamRateLimit(eventType, text string) bool {
	if eventType != "response.failed" {
		return false
	}
	text = strings.TrimSpace(text)
	if record, ok := parseLimitRecord(text); ok {
		return structuredRateLimit(record)
	}
	var header bool
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if header {
			// A dedicated upstream status line may label the immediately
			// following single JSON error body, not a batch of records.
			if record, ok := parseLimitRecord(line); ok {
				if obj, ok := record.(map[string]any); ok && limitRecord(obj, true) {
					return true
				}
			}
		}
		header = upstream429Header.MatchString(line)
		if record, ok := parseLimitRecord(line); ok {
			if structuredRateLimit(record) {
				return true
			}
			continue
		}
		if prefix, body, ok := strings.Cut(line, "{"); ok {
			if upstream429Header.MatchString(strings.TrimSpace(prefix)) {
				if record, ok := parseLimitRecord("{" + body); ok {
					if obj, ok := record.(map[string]any); ok && limitRecord(obj, true) {
						return true
					}
				}
			}
			continue
		}
		if !strings.ContainsAny(line, "[]}") && upstream429.MatchString(line) && upstream2004.MatchString(line) && modelRateLimitMessage(line) {
			return true
		}
	}
	return false
}

func parseLimitRecord(text string) (any, bool) {
	if text == "" || (text[0] != '{' && text[0] != '[') || !jsontext.Value(text).IsValid() {
		return nil, false
	}
	var record any
	err := json.Unmarshal([]byte(text), &record)
	return record, err == nil
}

func structuredRateLimit(record any) bool {
	switch record := record.(type) {
	case map[string]any:
		if limitRecord(record, false) {
			return true
		}
		for _, child := range record {
			if structuredRateLimit(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(record, structuredRateLimit)
	}
	return false
}

func limitRecord(record map[string]any, statusFromHeader bool) bool {
	status429 := statusFromHeader
	for _, field := range []string{"status", "status_code", "http_status"} {
		if status, ok := record[field]; ok {
			if status != float64(429) && status != "429" {
				return false
			}
			status429 = true
		}
	}
	message, _ := record["message"].(string)
	code := record["code"]
	return status429 && (code == float64(-2004) || code == "-2004") && modelRateLimitMessage(message)
}
