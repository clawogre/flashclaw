package telegram

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/model/codex"
)

const turnErrorHeading = "⚠️ FlashClaw 未完成本轮"

func turnErrorDetails(err error) (reason, detail string) {
	switch {
	case errors.Is(err, errReceiveMedia):
		return "telegram_attachment_unavailable", "未能保存 Telegram 附件。请确认文件不超过 20 MiB，稍后重新发送。"
	case errors.Is(err, conversation.ErrCompactionRebuild):
		return "compaction_rebuild_failed", "上下文压缩已保存，本轮暂时无法使用更新后的上下文回复。"
	case errors.Is(err, conversation.ErrCompactionInputTooLarge):
		return "compaction_input_too_large", "上下文压缩请求超出了上下文或请求大小限制，本次压缩未生效。"
	case errors.Is(err, conversation.ErrCompaction):
		return "compaction_failed", "上下文压缩失败，本次压缩未生效。"
	case errors.Is(err, conversation.ErrHistory):
		return "history_unavailable", "暂时无法读写对话记录。"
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
		return "codex_protocol", "未收到可用的 Codex 最终答复。若工具已经执行，操作不会自动回滚。"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded", "处理超时。若工具已经执行，操作不会自动回滚。"
	default:
		return "model_error", "模型暂时没能给出答复。"
	}
}

func sendTurnError(ctx context.Context, b *bot.Bot, k conversation.Key, detail, turnID, reason string) error {
	if err := paceTelegramMessage(ctx, false); err != nil {
		return err
	}
	text := turnErrorHeading + "\n" + detail + "\n排障编号：" + turnID + " · " + reason
	m, err := b.SendMessage(ctx, &bot.SendMessageParams{
		ChatID:          k.ChatID,
		MessageThreadID: k.ThreadID,
		Text:            text,
		Entities: []models.MessageEntity{{
			Type: models.MessageEntityTypePre, Length: len(utf16.Encode([]rune(text))),
		}},
	})
	noteBotMessage(ctx, m, err)
	// This is already a native Telegram message; never resend an uncertain result.
	noteTelegramThrottle(ctx, err)
	return confirmSend(k, m, err)
}

func turnErrorFields(err error, reason string) []zap.Field {
	fields := []zap.Field{zap.String("reason", reason), zap.String("error_type", fmt.Sprintf("%T", err))}
	if protocol := codex.ProtocolReason(err); protocol != "" {
		fields = append(fields, zap.String("protocol_reason", protocol))
	}
	return fields
}
