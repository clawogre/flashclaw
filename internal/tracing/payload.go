package tracing

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"strings"
)

const (
	PayloadLimit = 1 << 20
	maxDepth     = 64
)

func parseJSON(body []byte) (any, bool) {
	if !json.Valid(body) {
		return nil, false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var value any
	err := d.Decode(&value)
	return value, err == nil
}

// streamPreview preserves the structured preview bytes after validating the
// format and bounds. The independently captured SSE body remains available.
func streamPreview(body []byte) []byte {
	if !jsontext.Value(body).IsValid() {
		return []byte("{}")
	}
	value, ok := parseJSON(body)
	if !ok || !withinPreviewDepth(value, 0) {
		return []byte("{}")
	}
	return body
}

func withinPreviewDepth(value any, depth int) bool {
	if depth > maxDepth {
		return false
	}
	switch v := value.(type) {
	case map[string]any:
		for _, item := range v {
			if !withinPreviewDepth(item, depth+1) {
				return false
			}
		}
	case []any:
		for _, item := range v {
			if !withinPreviewDepth(item, depth+1) {
				return false
			}
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" && strings.ContainsRune("{[\"", rune(trimmed[0])) {
			if nested, ok := parseJSON([]byte(trimmed)); ok {
				return withinPreviewDepth(nested, depth+1)
			}
		}
	}
	return true
}
