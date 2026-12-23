package codex

import "errors"

// ErrArkPlanProtocol identifies an invalid or incomplete Ark Agent Plan response.
var ErrArkPlanProtocol = errors.New("invalid or incomplete Ark Agent Plan response")

type backendProtocolError struct {
	backend error
	reason  string
	cause   error
}

func (e *backendProtocolError) Error() string     { return e.backend.Error() + ": " + e.reason }
func (e *backendProtocolError) Is(err error) bool { return err == e.backend }
func (e *backendProtocolError) Unwrap() error     { return e.cause }

// ProtocolReason returns a fixed diagnostic label for ErrProtocol errors, or
// an empty string for unrelated errors. The label contains no provider data.
func ProtocolReason(err error) string {
	if reason, ok := errors.AsType[protocolReason](err); ok {
		return string(reason)
	}
	if errors.Is(err, ErrProtocol) {
		return "unspecified"
	}
	return ""
}

type protocolReason string

func (r protocolReason) Error() string { return ErrProtocol.Error() + ": " + string(r) }
func (r protocolReason) Unwrap() error { return ErrProtocol }

const (
	toolCallsDisabled     protocolReason = "tool_calls_disabled"
	toolUnavailable       protocolReason = "tool_unavailable"
	toolCallInvalid       protocolReason = "tool_call_invalid"
	toolCallDuplicate     protocolReason = "tool_call_duplicate"
	sseExpectedStream     protocolReason = "sse_expected_stream"
	sseEventSizeLimit     protocolReason = "sse_event_size_limit"
	sseTextSizeLimit      protocolReason = "sse_text_size_limit"
	sseStreamSizeLimit    protocolReason = "sse_stream_size_limit"
	sseInvalidEvent       protocolReason = "sse_invalid_event"
	sseTerminalStatus     protocolReason = "sse_terminal_not_completed"
	sseInvalidContent     protocolReason = "sse_invalid_message_content"
	sseNonTextCompaction  protocolReason = "sse_non_text_compaction"
	sseEmptyCompletion    protocolReason = "sse_empty_completion"
	sseResponseFailed     protocolReason = "sse_response_failed"
	sseResponseIncomplete protocolReason = "sse_response_incomplete"
	sseResponseCancelled  protocolReason = "sse_response_cancelled"
	sseErrorEvent         protocolReason = "sse_error_event"
	sseReadFailed         protocolReason = "sse_read_failed"
	sseUnexpectedEOF      protocolReason = "sse_unexpected_eof"
)
