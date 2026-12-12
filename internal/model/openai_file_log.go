package model

import (
	"encoding/json"
	"mime"
	"regexp"
	"strings"

	"flashclaw/internal/servicelog"
)

// Retain the data URL's media type and encoding, but omit its payload.
var fileLogDataURL = regexp.MustCompile(`(?i)\b(data:[a-z0-9.+_-]+/[a-z0-9.+_-]+;base64,)[a-z0-9+/=_-]+`)

func logOpenAIJSONBody(attempt *servicelog.InferenceAttempt, direction, contentType string, body []byte, readErr error, oversized bool) {
	if attempt == nil {
		return
	}
	text, outcome := "", "complete"
	switch {
	case readErr != nil:
		outcome = "incomplete_read"
	case oversized:
		outcome = "size_limit"
	case !isJSONLogMedia(contentType) || !isDiagnosticText(string(body)):
		outcome = "non_text"
	case !json.Valid(body) && ambiguousAttachmentText(string(body)):
		// A malformed quoted string may hide an escaped attachment boundary.
		outcome = "attachment_format_unverified"
	default:
		text = redactInlineData(string(body), fileLogDataURL, "${1}[attachment omitted]")
		text = redactOpenAIFileFields(text)
	}
	attempt.JSONBody(direction, contentType, text, outcome, len(body), readErr)
}

func isJSONLogMedia(contentType string) bool {
	if contentType == "" {
		return true
	}
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && (strings.HasPrefix(media, "text/") || media == "application/json" || strings.HasSuffix(media, "+json"))
}

func ambiguousAttachmentText(body string) bool {
	return strings.Contains(body, `\/`) || strings.Contains(body, `\u`) ||
		strings.Contains(body, `"file_data"`) || strings.Contains(body, `"b64_json"`) ||
		strings.Contains(body, `"input_audio"`) || strings.Contains(body, `"audio"`)
}

// Copy the original text apart from known inline attachment fields. Read
// complete quoted tokens rather than searching inside a prompt or tool output.
func redactOpenAIFileFields(body string) string {
	var out strings.Builder
	start := 0
	tokens := diagnosticJSONString.FindAllStringIndex(body, -1)
	for i := 0; i+1 < len(tokens); i++ {
		key, value := tokens[i], tokens[i+1]
		if strings.TrimSpace(body[key[1]:value[0]]) != ":" {
			continue
		}
		raw := body[key[0]:key[1]]
		field := raw[1 : len(raw)-1]
		if strings.Contains(field, `\`) {
			if json.Unmarshal([]byte(raw), &field) != nil {
				continue
			}
		}
		switch field {
		case "file_data", "b64_json":
			out.WriteString(body[start:value[0]])
			out.WriteString(`"[attachment omitted]"`)
			start = value[1]
			i++
		}
	}
	if start == 0 {
		return body
	}
	out.WriteString(body[start:])
	return out.String()
}
