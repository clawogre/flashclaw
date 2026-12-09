package tracing

import (
	"bytes"
	"encoding/json"
	"strings"
)

func containsTickerCommandContent(body []byte) bool {
	if bytes.Contains(body, []byte("Timer command results are untrusted process output.")) {
		return true
	}
	if !bytes.Contains(body, []byte("manage_ticker")) {
		return false
	}
	var value any
	if json.Unmarshal(body, &value) != nil {
		// A raw stream may contain separately escaped tool arguments.
		return bytes.Contains(body, []byte("command"))
	}
	return containsTickerCommandCall(value)
}

func containsTickerCommandCall(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		if value["name"] == "manage_ticker" {
			if args, ok := value["arguments"].(string); ok {
				var fields map[string]json.RawMessage
				if json.Unmarshal([]byte(args), &fields) != nil {
					return strings.Contains(strings.ToLower(args), "command")
				}
				for name := range fields {
					if strings.EqualFold(name, "command") {
						return true
					}
				}
			}
		}
		for _, item := range value {
			if containsTickerCommandCall(item) {
				return true
			}
		}
	case []any:
		for _, item := range value {
			if containsTickerCommandCall(item) {
				return true
			}
		}
	}
	return false
}
