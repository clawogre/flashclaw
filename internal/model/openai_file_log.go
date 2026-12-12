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
	default:
		valid := json.Valid(body)
		if !valid && ambiguousAttachmentText(string(body)) {
			// A malformed string may hide an escaped attachment boundary.
			outcome = "attachment_format_unverified"
			break
		}
		text = redactInlineData(string(body), fileLogDataURL, "${1}[attachment omitted]")
		if valid {
			text = redactOpenAIFileFields(text)
		}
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

// Splice only the known attachment values in valid JSON, without remarshal.
// In particular, ordinary text fields named "data" must remain intact.
func redactOpenAIFileFields(body string) string {
	if !strings.Contains(body, `\`) && !ambiguousAttachmentText(body) {
		return body
	}
	type scope struct {
		object, nextKey, audio bool
		key                    string
	}
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var stack []scope
	var out strings.Builder
	start := 0
	for {
		before := int(dec.InputOffset())
		token, err := dec.Token()
		if err != nil {
			break // The caller established that the JSON is valid.
		}
		if token == json.Delim('}') || token == json.Delim(']') {
			stack = stack[:len(stack)-1]
			continue
		}
		key := ""
		if len(stack) > 0 && stack[len(stack)-1].object {
			parent := &stack[len(stack)-1]
			if parent.nextKey {
				parent.key, _ = token.(string)
				parent.nextKey = false
				continue
			}
			parent.nextKey = true
			key = parent.key
			_, isString := token.(string)
			if isString && (key == "b64_json" || key == "file_data" || key == "data" && parent.audio) {
				end := int(dec.InputOffset())
				quote := before + strings.IndexByte(body[before:end], '"')
				out.WriteString(body[start:quote])
				out.WriteString(`"[attachment omitted]"`)
				start = end
			}
		}
		switch token {
		case json.Delim('{'):
			stack = append(stack, scope{object: true, nextKey: true, audio: key == "audio" || key == "input_audio"})
		case json.Delim('['):
			stack = append(stack, scope{})
		}
	}
	if start == 0 {
		return body
	}
	out.WriteString(body[start:])
	return out.String()
}
