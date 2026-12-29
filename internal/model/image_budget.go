package model

import (
	"errors"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/vision"
)

const (
	DefaultImageRequestMaxBytes = 64 << 20
	imageRequestWarnBytes       = 16 << 20
)

// LocalImageRequestOverflow is a local size rejection before the inference POST.
type LocalImageRequestOverflow struct{}

func (*LocalImageRequestOverflow) Error() string { return "model image request exceeds size limit" }

var ErrChatRequestTooLarge = errors.New("model chat request exceeds size limit")

// ImageRequestBudget carries the shared chat wire limit and image-specific settings.
type ImageRequestBudget struct {
	ChatTokenBudget            int64
	MaxBytes                   int
	UnknownModelTokensPerImage int
	Logger                     *zap.Logger
}

func (b ImageRequestBudget) Limit() int {
	if b.MaxBytes > 0 {
		return b.MaxBytes
	}
	return DefaultImageRequestMaxBytes
}

func (b ImageRequestBudget) Check(size int) error {
	if limit := b.Limit(); size > limit {
		return &conversation.RequestBudgetExceeded{Cause: &LocalImageRequestOverflow{}, Check: "image_request_wire", Unit: "bytes", Value: int64(size), Limit: int64(limit)}
	}
	return nil
}

// CheckChat applies the same byte limit to all chat requests. Image overflow
// retains its diagnostic type so existing image-history recovery can handle it.
func (b ImageRequestBudget) CheckChat(size int, hasImages bool) error {
	if hasImages {
		return b.Check(size)
	}
	if limit := b.Limit(); size > limit {
		return &conversation.RequestBudgetExceeded{Cause: ErrChatRequestTooLarge, Check: "chat_request_wire", Unit: "bytes", Value: int64(size), Limit: int64(limit)}
	}
	return nil
}

// ToolResultOverflow is the bounded wire substitute; the original stays in history.
const ToolResultOverflow = `{"error":"tool result exceeds size limit"}`

// WireToolResult is an eligible replacement for a reserved result placeholder.
type WireToolResult struct {
	Position int
	Output   string
	Extra    int // Encoded byte delta relative to the placeholder.
}

// ApplyShortWireToolResults replaces placeholders that need no extra bytes.
// It returns the remaining candidates in call order and the bytes saved.
func ApplyShortWireToolResults(results []WireToolResult, apply func(WireToolResult)) (larger []WireToolResult, saved int) {
	larger = results[:0]
	for _, result := range results {
		if result.Extra > 0 {
			larger = append(larger, result)
		} else {
			apply(result)
			saved -= result.Extra
		}
	}
	return larger, saved
}

// FitWireToolResults spends remaining wire bytes in call order.
func FitWireToolResults(remaining int, larger []WireToolResult, apply func(WireToolResult)) {
	for _, result := range larger {
		if result.Extra <= remaining {
			apply(result)
			remaining -= result.Extra
		}
	}
}

// WarnOutbound reports a large image POST at the transport boundary.
func (b ImageRequestBudget) WarnOutbound(operation string, size, imageCount int) {
	if b.Logger == nil || imageCount == 0 || size <= imageRequestWarnBytes {
		return
	}
	b.Logger.Warn("Large image inference request",
		zap.String("operation", operation), zap.Int("serialized_bytes", size), zap.Int("image_count", imageCount))
}

// ImagePartCount counts typed parts rather than strings in request content.
func ImagePartCount(urls map[int][]vision.ModelImage) int {
	n := 0
	for _, parts := range urls {
		n += len(parts)
	}
	return n
}
