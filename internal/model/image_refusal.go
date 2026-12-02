package model

import "net/http"

// ImageInputUnsupportedError reports an explicit refusal by the configured
// endpoint for a request that carried image parts.
type ImageInputUnsupportedError struct {
	Summary bool
}

func (*ImageInputUnsupportedError) Error() string {
	return "model endpoint rejected image input as unsupported"
}

// InferenceError contains the fields used to classify an upstream error. The
// classifier never returns any of their values to callers.
type InferenceError struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Param   string `json:"param"`
	Message string `json:"message"`
}

// IsImageRefusalStatus limits classification to request validation failures.
func IsImageRefusalStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}

func (e InferenceError) RefusesImageInput() bool {
	switch e.Type {
	case "", "invalid_request_error", "unsupported_image_input", "image_input_not_supported":
	default:
		return false
	}
	switch e.Code {
	case "unsupported_image_input", "image_input_not_supported":
		return true
	case "", "invalid_request_error", "unsupported_value":
		if e.Type == "unsupported_image_input" || e.Type == "image_input_not_supported" {
			return true
		}
		// Exact capability statements only. File, MIME, decoding and
		// generic invalid-request diagnostics do not establish capability.
		switch e.Message {
		case "Invalid content type. image_url is only supported by certain models.", "This model does not support image input.":
			return true
		}
	}
	return false
}
