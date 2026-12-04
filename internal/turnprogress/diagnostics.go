package turnprogress

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/model"
	"flashclaw/internal/model/codex"
	"flashclaw/internal/vision"
)

// SharedTurnErrorDetails recognizes shared image, compaction and history
// failures in precedence order. An empty reason means no match.
func SharedTurnErrorDetails(err error) (reason, detail string) {
	var unsupported *model.ImageInputUnsupportedError
	switch {
	case errors.Is(err, vision.ErrUnknownTokenRule):
		return "image_token_rule_unknown", "没有适用于该模型的本地图像 token 估算规则，图片请求未发送。"
	case errors.Is(err, vision.ErrExcessImagePatches):
		return "image_token_estimate_unavailable", "本地图像 token 估算规则无法处理这张图片的尺寸，图片请求未发送。"
	case errors.Is(err, conversation.ErrCompactionRebuild):
		return "compaction_rebuild_failed", "上下文压缩已保存，本轮暂时无法使用更新后的上下文回复。"
	case errors.Is(err, conversation.ErrCompactionInputTooLarge):
		return "compaction_input_too_large", "上下文压缩请求超出了上下文或请求大小限制，本次压缩未生效。"
	case errors.Is(err, conversation.ErrImageSummaryUnavailable):
		return "image_summary_unavailable", "摘要模型暂时不能接收历史图片，原上下文未压缩。"
	case errors.As(err, &unsupported):
		if unsupported.Summary {
			return "summary_image_input_unsupported", "配置的摘要端点拒绝接收图片。请改用支持图片输入的摘要模型。"
		}
		return "model_image_input_unsupported", "配置的主模型端点拒绝接收图片。请改用支持图片输入的主模型。"
	case errors.Is(err, conversation.ErrCompaction):
		return "compaction_failed", "上下文压缩失败，本次压缩未生效。"
	case errors.Is(err, conversation.ErrHistory):
		return "history_unavailable", "暂时无法读写对话记录。"
	default:
		return "", ""
	}
}

type buildVersionKey struct{}

// WithBuildVersion provides the running build version for turn diagnostics.
func WithBuildVersion(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, buildVersionKey{}, version)
}

// BuildVersion returns the build version bound to this context, if present.
func BuildVersion(ctx context.Context) string {
	version, _ := ctx.Value(buildVersionKey{}).(string)
	return version
}

// FormatTurnError formats a copyable notice using diagnostic text selected by the
// caller. It omits that text when the full notice would exceed maxUTF16.
func FormatTurnError(detail, diagnostic, timestamp, turnID, reason, version string, maxUTF16 int) string {
	explanation := "⚠️ FlashClaw 未完成本轮\n" + detail
	metadata := "\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · " + reason + "\nFlashClaw：" + version
	text := explanation + "\n\n原始错误：\n" + diagnostic + metadata
	if UTF16Units(text) > maxUTF16 {
		return explanation + metadata
	}
	return text
}

// LogTurnError writes the common fields and returns the RFC3339 occurrence
// time. It uses the error only for its type and fixed protocol label. The caller
// must select diagnostic text appropriate for its sinks.
func LogTurnError(logger *zap.Logger, message string, err error, diagnostic, reason string, now time.Time) string {
	timestamp := now.Format(time.RFC3339)
	fields := []zap.Field{zap.String("reason", reason), zap.String("error_type", fmt.Sprintf("%T", err)),
		zap.String("error", diagnostic), zap.String("occurred_at", timestamp)}
	if protocol := codex.ProtocolReason(err); protocol != "" {
		fields = append(fields, zap.String("protocol_reason", protocol))
	}
	logger.Warn(message, fields...)
	return timestamp
}
