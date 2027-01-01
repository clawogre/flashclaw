package turnprogress

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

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
		return "compaction_failed", "上下文压缩失败，原历史已保留。"
	case errors.Is(err, conversation.ErrHistory):
		return "history_unavailable", "暂时无法读写对话记录。"
	default:
		return "", ""
	}
}

// VisualTurnErrorDetails classifies image errors that can occur across channels.
func VisualTurnErrorDetails(err error) (reason, detail string) {
	switch {
	case errors.Is(err, vision.ErrInvalidID), errors.Is(err, vision.ErrImageStoreUnavailable), errors.Is(err, vision.ErrImageNotFound), errors.Is(err, vision.ErrImageMismatch):
		return "visual_image_unavailable", "暂时无法保存或按 ID 读取图片。"
	case errors.Is(err, vision.ErrUnsupportedFormat), errors.Is(err, vision.ErrWebPDepth):
		return "visual_image_unsupported", "图片格式不支持，或无法按无损规则转换。请发送静态 JPEG、PNG、WebP 或 GIF。"
	case errors.Is(err, vision.ErrImageLimit), errors.Is(err, vision.ErrSourceSafetyLimit):
		return "visual_photo_limit", "照片超过视觉输入的文件大小或像素上限。请缩小后再发。"
	case errors.Is(err, vision.ErrInvalidImage):
		return "visual_photo_format", "图片无效。请检查图片是否损坏。"
	default:
		return "", ""
	}
}

// ModelTurnErrorDetails classifies model failures in Telegram's precedence order.
func ModelTurnErrorDetails(err error) (reason, detail string) {
	if reason, detail := SharedTurnErrorDetails(err); reason != "" {
		return reason, detail
	}
	switch {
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
	case errors.Is(err, codex.ErrProxyAuthentication):
		return "proxy_authentication_denied", "A-Proxy 拒绝了认证。请检查该供应商的 api_key。"
	case errors.Is(err, codex.ErrLoginRequired):
		return "codex_login_required", "Codex 登录已失效。请让服务管理员用与服务相同的系统用户和工作目录重新登录。\n" +
			"在 flashclaw 的启动命令末尾加上 login，保留原有的 --workspace 和 --data-dir 参数。\n" +
			"未设置这两个参数时，可从服务的工作目录运行 flashclaw login。\n" +
			"RPM 部署示例见仓库 docs/rpm.md 的「Codex 重新登录」。"
	case errors.Is(err, codex.ErrQuota):
		return "codex_quota", "Codex 额度已用尽，或当前套餐不包含此用量。"
	case errors.Is(err, codex.ErrRateLimited):
		return "codex_rate_limited", "Codex 请求过于频繁，请稍后再发。"
	case errors.Is(err, codex.ErrAProxyProtocol):
		return "a_proxy_protocol", "未收到可用的 A-Proxy 最终答复。"
	case errors.Is(err, codex.ErrLocalProxyProtocol):
		return "x_proxy_protocol", "未收到可用的 X Proxy 最终答复。"
	case errors.Is(err, codex.ErrArkPlanProtocol):
		return "ark_plan_protocol", "未收到可用的 Ark Agent Plan 最终答复。"
	case errors.Is(err, codex.ErrProtocol):
		return "codex_protocol", "未收到可用的 Codex 最终答复。"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded", "处理超时。"
	default:
		return "", ""
	}
}

// CanDeliverTurn checks the delivery lifetime and the shared shutdown signal.
func CanDeliverTurn(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, conversation.ErrShutdown)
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

// ModelFailureExplanation appends observed inference facts or a safe local
// explanation, never wire content or a raw transport error.
func ModelFailureExplanation(err error, detail string) string {
	if local := model.LocalInferenceExplanation(err); local != "" {
		return appendModelFailureDetail(err, detail, local)
	}
	if inference, ok := model.InferenceFailureDiagnostic(err); ok {
		return appendModelFailureDetail(err, detail, describeInferenceFailure(inference))
	}
	return detail
}

func appendModelFailureDetail(err error, detail, explanation string) string {
	if detail == "" && errors.Is(err, conversation.ErrCompaction) {
		_, detail = SharedTurnErrorDetails(err)
	}
	if detail == "" {
		return explanation
	}
	return detail + "\n" + explanation
}

// PlanModelTurnError adds a safe explanation of observed model failures. An
// explicitly delivered provider error remains separate from that explanation.
func PlanModelTurnError(err error, detail, timestamp, turnID, reason, version string, maxInlineBytes int, fits func(string) bool) TurnErrorNotice {
	detail = ModelFailureExplanation(err, detail)
	text, state := model.ProviderOriginal(err)
	var unavailable string
	switch state {
	case model.ProviderOriginalComplete:
		return PlanTurnError(detail, text, timestamp, turnID, reason, version, maxInlineBytes, fits)
	case model.ProviderOriginalIncomplete:
		unavailable = "读取中断"
	case model.ProviderOriginalTooLarge:
		unavailable = "超出原文读取上限"
	case model.ProviderOriginalExceedsDeliveryLimit:
		unavailable = "超出本渠道可发送的原文大小上限"
	case model.ProviderOriginalNotText:
		unavailable = "上游响应不是有效的 UTF-8 文本"
	}
	if unavailable != "" {
		if detail != "" {
			detail += "\n"
		}
		detail += "未能取得完整原始错误（" + unavailable + "），未发送不完整内容。"
	}
	if model.LocalInferenceExplanation(err) != "" {
		return PlanTurnError(detail, "", timestamp, turnID, reason, version, maxInlineBytes, fits)
	}
	if inference, observed := model.InferenceFailureDiagnostic(err); observed && (inference.Stage == model.InferenceRequest || inference.Problem == model.InferenceTimeout || inference.Problem == model.InferenceReadInterrupted) {
		// A transport failure has no trustworthy upstream error to quote.
		// Do not turn a potentially credential-bearing cause into chat text.
		return planTurnError(detail, "", timestamp, turnID, reason, version, "本地错误", maxInlineBytes, fits)
	}
	return planTurnError(detail, model.ProviderLocalError(err).Error(), timestamp, turnID, reason, version, "本地错误", maxInlineBytes, fits)
}

const TurnErrorFilename = "flashclaw-error.txt"

// TurnErrorNotice keeps diagnostic text separate from the explanatory notice.
// Attachment is the exact UTF-8 text to upload, or empty for an inline notice.
type TurnErrorNotice struct {
	Text       string
	Attachment string
	label      string
}

// PlanTurnError keeps a short original intact and never truncates a long one.
// The channel supplies the limit of its concrete sending API.
func PlanTurnError(detail, original, timestamp, turnID, reason, version string, maxInlineBytes int, fits func(string) bool) TurnErrorNotice {
	return planTurnError(detail, original, timestamp, turnID, reason, version, "原始错误", maxInlineBytes, fits)
}

func planTurnError(detail, diagnostic, timestamp, turnID, reason, version, label string, maxInlineBytes int, fits func(string) bool) TurnErrorNotice {
	explanation := "⚠️ FlashClaw 未完成本轮"
	if detail != "" {
		explanation += "\n" + detail
	}
	metadata := "\n\n发生时间：" + timestamp + "\n排障编号：" + turnID + " · " + reason + "\nFlashClaw：" + version
	if diagnostic == "" {
		return TurnErrorNotice{Text: explanation + metadata}
	}
	heading := "\n\n" + label + "：\n"
	if len(explanation)+len(heading)+len(diagnostic)+len(metadata) <= maxInlineBytes && !strings.ContainsFunc(diagnostic, fileOnlyErrorRune) {
		inline := explanation + heading + diagnostic + metadata
		if fits(inline) {
			return TurnErrorNotice{Text: inline}
		}
	}
	return TurnErrorNotice{Text: explanation + metadata, Attachment: diagnostic, label: label}
}

// Preserve control characters in the TXT rather than embedding them in chat.
func fileOnlyErrorRune(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
}

func (n TurnErrorNotice) AfterUpload(confirmed bool) string {
	label := n.label
	if label == "" {
		label = "原始错误"
	}
	if confirmed {
		return n.Text + "\n\n" + label + "见附件：" + TurnErrorFilename
	}
	return n.Text + "\n\n未能确认" + label + "附件已送达。请先检查当前聊天是否收到 " + TurnErrorFilename + "。"
}

// LogTurnError writes the common fields and returns the RFC3339 occurrence
// time. It uses the error only for its type and fixed Codex labels. The caller
// must select diagnostic text appropriate for its sinks.
func LogTurnError(logger *zap.Logger, message string, err error, diagnostic, reason string, now time.Time) string {
	timestamp := now.Format(time.RFC3339)
	fields := []zap.Field{zap.String("reason", reason), zap.String("error_type", fmt.Sprintf("%T", err)),
		zap.String("error", diagnostic), zap.String("occurred_at", timestamp)}
	if protocol := codex.ProtocolReason(err); protocol != "" {
		fields = append(fields, zap.String("protocol_reason", protocol))
	}
	if request := codex.RequestFailureReason(err); request != "" {
		fields = append(fields, zap.String("codex_request_reason", request))
	}
	if d, ok := model.InferenceFailureDiagnostic(err); ok {
		fields = append(fields, zap.String("model_failure_stage", string(d.Stage)), zap.String("model_failure_kind", string(d.Problem)),
			zap.Int("model_http_status", d.Status), zap.Bool("model_received_body", d.ReceivedBody),
			zap.String("model_terminal", d.Terminal()), zap.Duration("model_elapsed", d.Elapsed))
	}
	logger.Warn(message, fields...)
	return timestamp
}
