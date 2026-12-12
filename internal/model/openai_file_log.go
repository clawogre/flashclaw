package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"regexp"
	"strings"
	"unicode/utf8"

	"flashclaw/internal/servicelog"
)

const fileLogAttachmentOmitted = "[attachment omitted]"

var (
	fileLogDataStart = regexp.MustCompile(`(?i)\bdata:(?:[a-z0-9!#$%&*+.^_|~=-]+/|[;,])`)
	// RFC 2397 permits a default media type, MIME parameters before the
	// optional base64 flag, and percent escapes in both metadata and data.
	fileLogDataURL = regexp.MustCompile(`(?i)^(data:(?:[a-z0-9!#$%&*+.^_|~=-]+/[a-z0-9!#$%&*+.^_|~=-]+)?(?:;[^\s,;"\\<>{}\[\]]+)*,)[^\s"'\\<>{}\[\]]*`)
)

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
	case !utf8.Valid(body):
		outcome = "non_text"
	case json.Valid(body):
		// Use the body, not the upstream header, to recognize JSON.
		text = redactOpenAIJSON(string(body), 0)
	case !isJSONLogMedia(contentType) || !isDiagnosticText(string(body)):
		outcome = "non_text"
	case ambiguousAttachmentText(string(body)):
		outcome = "attachment_format_unverified"
	default:
		text = redactFileLogDataURLs(string(body))
	}
	attempt.JSONBody(direction, contentType, text, outcome, len(body), readErr)
}

func logOpenAIDecodeFailure(attempt *servicelog.InferenceAttempt, body []byte, err error) {
	if attempt == nil {
		return
	}
	if !json.Valid(body) {
		// Use the syntax checker's error rather than a decoder message that
		// may embed portions of the unfiltered response.
		var raw json.RawMessage
		attempt.JSONFailure("decode_response", "invalid_json", json.Unmarshal(body, &raw))
		return
	}
	var fieldType *json.UnmarshalTypeError
	if errors.As(err, &fieldType) {
		attempt.JSONFailure("decode_response", "invalid_response_structure", fieldType)
		return
	}
	// Strict v2 decoding also rejects duplicate names and invalid values
	// that v1 accepts. Don't copy opaque values from its error text.
	attempt.JSONFailure("decode_response", "invalid_response_structure", fmt.Errorf("response rejected by strict schema decoder (%T)", err))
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
		strings.Contains(body, `\"`) || strings.Contains(body, `"file_data"`) || strings.Contains(body, `"b64_json"`) ||
		strings.Contains(body, `"input_audio"`) || strings.Contains(body, `"audio"`)
}

func redactFileLogDataURLs(text string) string {
	var out strings.Builder
	start := 0
	for {
		next := fileLogDataStart.FindStringIndex(text[start:])
		if next == nil {
			if start == 0 {
				return text
			}
			out.WriteString(text[start:])
			return out.String()
		}
		url := start + next[0]
		part := text[url:]
		match := fileLogDataURL.FindStringSubmatchIndex(part)
		// If the header or an escape obscures the payload boundary, omit the
		// entire value rather than record a fragment of the attachment.
		if match == nil || match[1] < len(part) && part[match[1]] == '\\' {
			return fileLogAttachmentOmitted
		}
		out.WriteString(text[start:url])
		out.WriteString(part[:match[3]])
		out.WriteString(fileLogAttachmentOmitted)
		start = url + match[1]
	}
}

// Splice only changed string tokens; retain untouched JSON and ordinary
// string data. Structured tool arguments and content may themselves be JSON.
func redactOpenAIJSON(body string, depth int) string {
	if !strings.Contains(body, `\`) && !ambiguousAttachmentText(body) && !fileLogDataStart.MatchString(body) {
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
		value, quoted := token.(string)
		var key string
		var audioData bool
		if len(stack) > 0 && stack[len(stack)-1].object {
			parent := &stack[len(stack)-1]
			if parent.nextKey {
				parent.key, parent.nextKey = value, false
			} else {
				parent.nextKey, key = true, parent.key
				audioData = key == "data" && parent.audio
			}
		}
		if quoted {
			var filtered string
			if key == "b64_json" || key == "file_data" || audioData {
				filtered = fileLogAttachmentOmitted
			} else {
				filtered = redactOpenAIString(value, key, depth)
			}
			if filtered != value {
				end := int(dec.InputOffset())
				quote := before + strings.IndexByte(body[before:end], '"')
				out.WriteString(body[start:quote])
				encoded, _ := json.Marshal(filtered)
				out.Write(encoded)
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

func redactOpenAIString(value, key string, depth int) string {
	if key == "arguments" || key == "content" {
		trimmed := strings.TrimSpace(value)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			if depth == 4 {
				return fileLogAttachmentOmitted
			}
			if json.Valid([]byte(value)) {
				return redactOpenAIJSON(value, depth+1)
			}
			if ambiguousAttachmentText(value) {
				return fileLogAttachmentOmitted
			}
		}
	}
	return redactFileLogDataURLs(value)
}
