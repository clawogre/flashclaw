package codex

import (
	"errors"

	"flashclaw/internal/model"
)

type inferenceRequestError struct {
	cause  error
	reason string
}

func (e *inferenceRequestError) Error() string {
	return "send Codex inference request: " + e.cause.Error()
}

func (e *inferenceRequestError) Unwrap() error { return e.cause }

// RequestFailureReason returns a fixed label for an inference request failure
// without a response. The label describes the observed error.
func RequestFailureReason(err error) string {
	if request, ok := errors.AsType[*inferenceRequestError](err); ok {
		return request.reason
	}
	return ""
}

func classifyRequestFailure(err error) string {
	var transport *transportError
	if errors.As(err, &transport) && transport.construction {
		return "request_construction"
	}
	return model.InferenceTransportReason(err)
}
