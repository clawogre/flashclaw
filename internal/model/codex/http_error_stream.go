package codex

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strings"
)

func isErrorEventStream(mediaType, contentType, raw string) bool {
	base, _, _ := strings.Cut(contentType, ";")
	raw = strings.TrimPrefix(raw, "\ufeff")
	if mediaType == "text/event-stream" || strings.EqualFold(strings.TrimSpace(base), "text/event-stream") {
		// Some proxies reuse the streaming Content-Type for a standalone JSON
		// error. A complete JSON object is not an SSE frame.
		body := strings.TrimSpace(raw)
		return !strings.HasPrefix(body, "{") || !jsontext.Value(body).IsValid()
	}
	// The gateway may also rewrite a real stream's Content-Type. An ID,
	// comment or retry field alone is not enough: check every line for event
	// structure, including after an empty ID field or an ignored field.
	for line := range strings.FieldsFuncSeq(raw, func(r rune) bool { return r == '\r' || r == '\n' }) {
		field, value := splitErrorSSEField(line)
		if field == "data" || (field == "event" && (value == "error" || strings.HasPrefix(value, "response."))) {
			return true
		}
	}
	return false
}

func splitErrorSSEField(line string) (field, value string) {
	field, value, _ = strings.Cut(line, ":")
	return field, strings.TrimPrefix(value, " ")
}

// httpStreamErrorMessage is only for display on HTTP failure. Do not run the
// inference parser, which can change usage, tracing and response state.
func httpStreamErrorMessage(raw string) string {
	raw = strings.TrimPrefix(raw, "\ufeff")
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	var frame strings.Builder
	var name, message string
	var haveData, failed bool
	for raw != "" {
		line, rest, ended := strings.Cut(raw, "\n")
		if !ended {
			return ""
		}
		raw = rest
		if line != "" {
			field, value := splitErrorSSEField(line)
			switch field {
			case "event":
				name = value
			case "data":
				if haveData {
					frame.WriteByte('\n')
				}
				haveData = true
				frame.WriteString(value)
				if frame.Len() > maxSSEEventBytes {
					return ""
				}
			}
			continue
		}
		if haveData && frame.String() != "[DONE]" {
			var event struct {
				Type    string `json:"type"`
				Message string `json:"message"`
				Error   struct {
					Message string `json:"message"`
				} `json:"error"`
				Response struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"response"`
			}
			if jsonv2.Unmarshal([]byte(frame.String()), &event) != nil || event.Type == "" ||
				(name != "" && name != "message" && name != event.Type) {
				return ""
			}
			switch event.Type {
			case "response.failed", "response.incomplete", "response.cancelled", "error":
				if failed {
					return ""
				}
				failed = true
				for _, candidate := range []string{event.Response.Error.Message, event.Error.Message, event.Message} {
					if candidate != "" {
						if message != "" && message != candidate {
							return ""
						}
						message = candidate
					}
				}
			}
		}
		frame.Reset()
		name, haveData = "", false
	}
	if haveData {
		return "" // EOF without the event delimiter is not a complete frame.
	}
	return message
}
