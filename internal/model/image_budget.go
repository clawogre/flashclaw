package model

import (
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

// ImageRequestBudget applies only to requests with native image parts.
type ImageRequestBudget struct {
	ChatTokenBudget            int64
	InputTokenLimit            int64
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
