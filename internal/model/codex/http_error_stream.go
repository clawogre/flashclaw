package codex

import (
	jsonv2 "encoding/json/v2"
	"strings"
)

func isErrorEventStream(mediaType, contentType, raw string) bool {
	base, _, _ := strings.Cut(contentType, ";")
	if mediaType == "text/event-stream" || strings.EqualFold(strings.TrimSpace(base), "text/event-stream") {
		return true
	}
	// Some gateways rewrite Content-Type but retain recognizable SSE framing.
	first := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
	return strings.HasPrefix(first, "data:") || strings.HasPrefix(first, "event:") ||
		strings.HasPrefix(first, "id:") || strings.HasPrefix(first, "retry:") || strings.HasPrefix(first, ":")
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
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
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
