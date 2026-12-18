package model

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"reflect"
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
	fileLogDataHeader    = regexp.MustCompile(`(?i)^(data:(?:[a-z0-9!#$%&*+.^_|~=-]+/[a-z0-9!#$%&*+.^_|~=-]+)?(?:;[^\s,;"\\<>{}\[\]]+)*,)`)
	fileLogBase64Payload = regexp.MustCompile(`(?i)^(?:[a-z0-9+/=_-]|%[0-9a-f]{2})*`)
	fileLogTextPayload   = regexp.MustCompile(`(?i)^(?:[a-z0-9$_.+!*'(),;:@=&~/?#-]|%[0-9a-f]{2})*`)
)

func logOpenAIJSONBody(attempt *servicelog.InferenceAttempt, direction, contentType string, body []byte, readErr error, oversized bool) {
	if !attempt.DebugEnabled() {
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
		text = redactFileLogDataURLs(string(body), false)
	}
	attempt.JSONBody(direction, contentType, text, outcome, len(body), readErr)
}

func logOpenAIDecodeFailure(attempt *servicelog.InferenceAttempt, body []byte, err error) {
	if !attempt.DebugEnabled() {
		return
	}
	if !json.Valid(body) {
		// Use the syntax checker's error rather than a decoder message that
		// may embed portions of the unfiltered response.
		var raw json.RawMessage
		attempt.JSONFailure("decode_response", "invalid_json", json.Unmarshal(body, &raw))
		return
	}
	if fieldType, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		attempt.JSONFailure("decode_response", "invalid_response_structure", fieldType)
		return
	}
	// Strict decoder errors may carry unfiltered JSON values and property
	// names. Log only type metadata and fixed schema path components.
	if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok && errors.Is(syntax, jsontext.ErrDuplicateName) {
		attempt.JSONFailure("decode_response", "invalid_response_structure", fmt.Errorf("duplicate JSON field at %s (byte %d)", openAISchemaPath(syntax.JSONPointer), syntax.ByteOffset))
		return
	}
	if semantic, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
		attempt.JSONFailure("decode_response", "invalid_response_structure", fmt.Errorf("strict JSON field %s: expected %s, got %s (byte %d)",
			openAISchemaPath(semantic.JSONPointer), openAIExpectedJSONKind(semantic.GoType), openAIActualJSONKind(semantic.JSONKind), semantic.ByteOffset))
		return
	}
	attempt.JSONFailure("decode_response", "invalid_response_structure", fmt.Errorf("response rejected by strict schema decoder (%T)", err))
}

func openAISchemaPath(pointer jsontext.Pointer) string {
	if pointer == "" {
		return "/ (root)"
	}
	var path strings.Builder
	for token := range pointer.Tokens() {
		path.WriteByte('/')
		switch token {
		case "choices", "usage", "message", "role", "phase", "content", "tool_calls", "function_call", "refusal", "finish_reason":
			path.WriteString(token)
		default:
			if token == "" || len(token) > 6 || strings.ContainsFunc(token, func(r rune) bool { return r < '0' || r > '9' }) {
				path.WriteString("[unknown field]")
				return path.String()
			}
			path.WriteString(token)
		}
	}
	return path.String()
}

func openAIExpectedJSONKind(t reflect.Type) string {
	if t == nil {
		return "schema-compatible value"
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Struct, reflect.Map:
		return "object"
	default:
		return t.Kind().String()
	}
}

func openAIActualJSONKind(kind jsontext.Kind) string {
	switch kind {
	case '[':
		return "array"
	case '{':
		return "object"
	case 'f', 't':
		return "boolean"
	case 0:
		return "unknown kind"
	default:
		return kind.String()
	}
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

func redactFileLogDataURLs(text string, urlField bool) string {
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
		header := fileLogDataHeader.FindStringIndex(part)
		if header == nil {
			return fileLogAttachmentOmitted
		}
		end := header[1]
		if urlField && strings.TrimSpace(text[:url]) == "" {
			// The decoded field is the URL: punctuation can be part of the
			// payload, not a delimiter in surrounding prose.
			return text[:url+end] + fileLogAttachmentOmitted
		}
		payload := fileLogTextPayload
		if strings.HasSuffix(strings.ToLower(part[:end-1]), ";base64") {
			payload = fileLogBase64Payload
		}
		payloadEnd := end + payload.FindStringIndex(part[end:])[1]
		// An incomplete percent or backslash escape leaves the boundary
		// uncertain. Do not keep a fragment of the attachment.
		if payloadEnd < len(part) && (part[payloadEnd] == '\\' || part[payloadEnd] == '%') {
			return fileLogAttachmentOmitted
		}
		out.WriteString(text[start : url+end])
		out.WriteString(fileLogAttachmentOmitted)
		start = url + payloadEnd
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
	switch key {
	case "url", "image_url", "file_url", "audio_url":
		return redactFileLogDataURLs(value, true)
	default:
		return redactFileLogDataURLs(value, false)
	}
}
