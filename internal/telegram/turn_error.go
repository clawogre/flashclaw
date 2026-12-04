package telegram

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
	"git.wolfogre.com/clawogre/flashclaw/internal/vision"
)

const turnErrorHeading = "⚠️ FlashClaw 未完成本轮"

var (
	errVisualPhotoSource      = errors.New("visual photo requires a human-sent Telegram message")
	errVisualPhotoUnavailable = errors.New("could not download Telegram visual photo")
)

type visualPhotoModelError struct{ cause error }

func (e *visualPhotoModelError) Error() string {
	return "visual model request failed: " + e.cause.Error()
}
func (e *visualPhotoModelError) Unwrap() error { return e.cause }

func turnErrorDetails(err error) (reason, detail string) {
	var visualFailure *visualPhotoModelError
	var unsupported *model.ImageInputUnsupportedError
	switch {
	case errors.Is(err, errMediaGroupUnavailable), errors.Is(err, errMediaGroupDownload):
		return "telegram_media_group_unavailable", "无法读取这组附件中的全部文件，请重新发送整组附件。"
	case errors.Is(err, errVisualPhotoSource):
		return "visual_photo_source", "未处理由机器人代发或自动转发的照片。请在当前话题亲自发送。"
	case errors.Is(err, errVisualPhotoUnavailable):
		return "visual_photo_unavailable", "未能从 Telegram 下载照片，模型没有看到图片。"
	case errors.Is(err, vision.ErrInvalidID), errors.Is(err, vision.ErrImageStoreUnavailable), errors.Is(err, vision.ErrImageNotFound), errors.Is(err, vision.ErrImageMismatch):
		return "visual_image_unavailable", "暂时无法保存或按 ID 读取图片。"
	case errors.Is(err, vision.ErrUnsupportedFormat), errors.Is(err, vision.ErrWebPDepth):
		return "visual_image_unsupported", "图片格式不支持，或无法按无损规则转换。请发送静态 JPEG、PNG、WebP 或 GIF。"
	case errors.Is(err, vision.ErrImageLimit), errors.Is(err, vision.ErrSourceSafetyLimit):
		return "visual_photo_limit", "照片超过视觉输入的文件大小或像素上限。请缩小后再发。"
	case errors.Is(err, vision.ErrInvalidImage):
		return "visual_photo_format", "图片无效。请检查图片是否损坏。"
	case errors.Is(err, errReceiveMedia):
		return "telegram_attachment_unavailable", "未能保存 Telegram 附件。请确认文件不超过 20 MiB，稍后重新发送。"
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
	case errors.Is(err, model.ErrCopilotNotLoggedIn):
		return "copilot_not_logged_in", "GitHub Copilot 尚未登录。请让服务管理员用相同的系统用户和启动目录运行 flashclaw login <供应商ID>。"
	case errors.Is(err, model.ErrCopilotLoginExpired):
		return "copilot_login_expired", "GitHub Copilot 登录已失效。请让服务管理员用 flashclaw login <供应商ID> 重新登录。"
	case errors.Is(err, model.ErrCopilotAccessDenied):
		return "copilot_access_denied", "GitHub Copilot 拒绝访问。请检查账号的 Copilot 权限和组织策略，再登录或重选模型。"
	case errors.Is(err, model.ErrCopilotCatalog):
		return "copilot_catalog_unavailable", "无法加载当前账号的 GitHub Copilot 模型目录，请稍后重试。"
	case errors.Is(err, conversation.ErrTopicModelUnavailable):
		return "topic_model_unavailable", "所选模型不可用，请使用 /models 重选。"
	case errors.Is(err, codex.ErrLoginRequired):
		return "codex_login_required", "Codex 登录已失效。请让服务管理员用与服务相同的系统用户和工作目录重新登录。\n" +
			"在 flashclaw 的启动命令末尾加上 login，保留原有的 --workspace 和 --data-dir 参数。\n" +
			"未设置这两个参数时，可从服务的工作目录运行 flashclaw login。\n" +
			"RPM 部署示例见仓库 docs/rpm.md 的「Codex 重新登录」。"
	case errors.Is(err, codex.ErrQuota):
		return "codex_quota", "Codex 额度已用尽，或当前套餐不包含此用量。"
	case errors.Is(err, codex.ErrRateLimited):
		return "codex_rate_limited", "Codex 请求过于频繁，请稍后再发。"
	case errors.Is(err, codex.ErrProtocol):
		return "codex_protocol", "未收到可用的 Codex 最终答复。"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded", "处理超时。"
	case errors.As(err, &visualFailure):
		return "visual_model_error", "没有收到图片分析结果。本轮未回退到纯文字。"
	default:
		return "model_error", "模型暂时没能给出答复。"
	}
}

type buildVersionKey struct{}

// WithBuildVersion provides the running build version for Telegram diagnostics.
func WithBuildVersion(ctx context.Context, version string) context.Context {
	return context.WithValue(ctx, buildVersionKey{}, version)
}

func formatTurnError(detail, diagnostic, timestamp, turnID, reason, version string) string {
	explanation := turnErrorHeading + "\n" + detail
	metadata := "\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · " + reason + "\nFlashClaw：" + version
	text := explanation + "\n\n原始错误：\n" + diagnostic + metadata
	if utf16Units(text) > turnProgressMaxUTF16 {
		return explanation + metadata
	}
	return text
}

func sendTurnError(ctx context.Context, b *bot.Bot, k conversation.Key, text string) error {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return err
	}
	m, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		Text:            text,
		Entities: []models.MessageEntity{{
			Type: models.MessageEntityTypePre, Length: utf16Units(text),
		}},
	})
	noteBotMessage(ctx, m, err)
	// This is already a native Telegram message; never resend an uncertain result.
	noteTelegramThrottle(ctx, err)
	return confirmSend(k, m, err)
}

func logTurnError(logger *zap.Logger, message string, err error, reason string, now time.Time) (diagnostic, timestamp string) {
	diagnostic = err.Error()
	timestamp = now.Format(time.RFC3339)
	fields := []zap.Field{zap.String("reason", reason), zap.String("error_type", fmt.Sprintf("%T", err)),
		zap.String("error", diagnostic), zap.String("occurred_at", timestamp)}
	if protocol := codex.ProtocolReason(err); protocol != "" {
		fields = append(fields, zap.String("protocol_reason", protocol))
	}
	logger.Warn(message, fields...)
	return diagnostic, timestamp
}
