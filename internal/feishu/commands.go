package feishu

import (
	"context"
	"fmt"
	"strings"
	"time"

	"flashclaw/internal/busyturn"
	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/turnprogress"
)

func (b bot) withModelResolver(session *conversation.Session) *conversation.Session {
	if b.telemetry.ModelMenus != nil {
		session = session.WithTopicModelResolver(b.telemetry.ModelMenus)
	}
	return session
}

func (b bot) serveCommand(ctx context.Context, in incoming, key conversation.Key, session *conversation.Session) error {
	var notice string
	var err error
	switch in.command {
	case chatcommands.New:
		reset := session.Reset
		if in.incognito {
			reset = func(ctx context.Context) error { return b.scoped.History.ResetIncognito(ctx, key, in.pendingID) }
		}
		if b.scopedShells != nil {
			err = b.scopedShells.ResetTopic(ctx, key, reset)
		} else {
			err = reset(ctx)
		}
		if err == nil {
			debugTracker(ctx).ClearTool()
			b.menus.clear(in.chat)
			if b.questions != nil {
				b.questions.close(ctx, scopeFor(b.cfg, in))
			}
			notice = "本会话已重置。"
			var info string
			if b.scoped != nil && b.scoped.History != nil {
				info = chatcommands.ResetModelInfo(ctx, b.telemetry.ModelMenus, b.scoped.History, key)
			}
			if in.incognito {
				if b.sendIncognitoMenu(ctx, in, key, info) == nil {
					return nil
				}
				notice = "无痕会话已创建，但选择卡发送失败。请重发 /new 无痕。"
			} else {
				notice += info
			}
		}
	case chatcommands.Compact:
		var result conversation.CompactionResult
		progress := new(progressHistory)
		progressCtx, _, finish := b.startProgressHistory(ctx, in.chat, in.id, progress, false)
		images, imageErr := b.scopedImages(ctx, key, scopeFor(b.cfg, in))
		b.warnImageReplay(imageErr)
		progressCtx = conversation.WithImageReplayOnly(conversation.WithImageStore(progressCtx, images))
		result, err = session.Compact(progressCtx)
		receipt := finish(nil)
		if err == nil {
			notice = chatcommands.CompactionReceipt(result)
			if result.Outcome == conversation.CompactionApplied && strings.Contains(receipt.Text, notice) {
				return nil
			}
		}
	case chatcommands.Tickers:
		var plain bool
		notice, plain, err = b.listTickers(ctx, in, key)
		if err == nil && plain {
			i := 0
			for part := range chatcommands.TickerReplyParts(notice) {
				delivery := in
				if i != 0 {
					delivery.replyUUIDSuffix += fmt.Sprintf("\x00tickers_%d", i)
				}
				if err := b.sendCommandPost(ctx, delivery, plainPost(part)); err != nil {
					return err
				}
				i++
			}
			return nil
		}
	case chatcommands.Models, chatcommands.Providers:
		return b.serveMenu(ctx, in, key)
	default:
		return nil
	}
	if err != nil {
		_, notice = turnprogress.ModelTurnErrorDetails(err)
		notice = turnprogress.ModelFailureExplanation(err, notice)
		if notice == "" {
			notice = "命令执行失败，请稍后重试。"
		}
		b.logger.Warn("Feishu command failed")
	}
	if delivery := b.commandReply(ctx, in, notice); err == nil {
		err = delivery
	}
	return err
}

func (b bot) commandReply(ctx context.Context, in incoming, text string) error {
	return b.sendCommandPost(ctx, in, richText(text))
}

func (b bot) sendCommandPost(ctx context.Context, in incoming, content string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	debugTracker(ctx).SetPhase(busyturn.Send)
	request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
	defer cancel()
	err := b.reply(request, in, content)
	if err != nil {
		b.reportFinalFailure(err)
	}
	return err
}

func (b bot) listTickers(ctx context.Context, in incoming, key conversation.Key) (string, bool, error) {
	store, err := b.bindTickers(ctx, key, scopeFor(b.cfg, in))
	if err != nil {
		return "", false, err
	}
	now := time.Now()
	cmd := conversation.TickerCommand{Action: "list"}
	result, err := cmd.Execute(ctx, store, key, now)
	if err != nil {
		return "", false, err
	}
	if len(result.Tickers) == 0 {
		return "当前聊天没有定时器。", false, nil
	}
	var text strings.Builder
	var plain bool
	fmt.Fprintf(&text, "🗓️ 当前聊天的定时器（%d 个）", len(result.Tickers))
	for _, ticker := range result.Tickers {
		fmt.Fprintf(&text, "\n\n%s\n间隔：每 %s\n下次：%s", ticker.Name, chatcommands.TickerInterval(ticker.Interval()), chatcommands.TickerScheduledTime(ticker.NextAt, now, ticker.Interval()))
		if ticker.ExpiresAt == nil {
			text.WriteString("\n到期时间：永久")
		} else {
			fmt.Fprintf(&text, "\n到期：%s", chatcommands.TickerScheduledTime(*ticker.ExpiresAt, now, ticker.Interval()))
		}
		text.WriteString("\n" + ticker.Description)
		chatcommands.AppendTickerCommand(&text, ticker)
		plain = plain || ticker.Command != nil
	}
	return text.String(), plain, nil
}
