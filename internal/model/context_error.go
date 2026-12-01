package model

import "strings"

// IsContextOverflow reports whether a structured provider error code indicates
// that the input exceeded the model's context window.
func IsContextOverflow(codes ...string) bool {
	for _, code := range codes {
		switch strings.ToLower(code) {
		case "context_length_exceeded", "context_window_exceeded":
			return true
		}
	}
	return false
}
