package feishu

import (
	"context"
	"fmt"
	"strings"
	"time"

	"flashclaw/internal/chatcommands"
	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/turnprogress"
)

func (b bot) session(key conversation.Key) *conversation.Session {
	session := conversation.New(b.model, b.history.writer, key)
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
		if b.shells != nil {
			err = b.shells.executor.ResetTopic(ctx, key, session.Reset)
		} else {
			err = session.Reset(ctx)
		}
		if err == nil {
			b.menus.clear(in.chat)
			notice = "已开启新对话。"
		}
	case chatcommands.Compact:
		var result conversation.CompactionResult
		progress := new(progressHistory)
		progressCtx, _, finish := b.startProgressHistory(ctx, in.id, progress, false)
		images, _, imageErr := b.scopedImages(ctx, key, scopeFor(b.cfg, in), false)
		b.warnImageReplay(imageErr)
		progressCtx = conversation.WithImageReplayOnly(conversation.WithImageStore(progressCtx, images))
		result, err = session.Compact(progressCtx)
		finish()
		if err == nil {
			notice = chatcommands.CompactionReceipt(result)
			if result.Outcome == conversation.CompactionApplied && strings.Contains(progress.shown, notice) {
				return nil
			}
		}
	case chatcommands.Tickers:
		notice, err = b.listTickers(ctx, in, key)
	case chatcommands.Models, chatcommands.Providers:
		return b.serveMenu(ctx, in, key)
	default:
		return nil
	}
	if err != nil {
		_, notice = turnprogress.ModelTurnErrorDetails(err)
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
	if ctx.Err() != nil {
		return ctx.Err()
	}
	request, cancel := context.WithTimeout(ctx, sdkRequestTimeout)
	defer cancel()
	err := b.reply(request, in, encodeSingleNodePost("text", text))
	if err != nil {
		b.reportFinalFailure(err)
	}
	return err
}

func (b bot) listTickers(ctx context.Context, in incoming, key conversation.Key) (string, error) {
	store, err := b.history.writer.BindFeishuTickers(ctx, key, scopeFor(b.cfg, in), b.history.authorize)
	if err != nil {
		return "", err
	}
	now := time.Now()
	cmd := conversation.TickerCommand{Action: "list"}
	result, err := cmd.Execute(ctx, store, key, now)
	if err != nil {
		return "", err
	}
	if len(result.Tickers) == 0 {
		return "当前聊天没有定时器。", nil
	}
	var text strings.Builder
	fmt.Fprintf(&text, "🗓️ 当前聊天的定时器（%d 个）", len(result.Tickers))
	for _, ticker := range result.Tickers {
		fmt.Fprintf(&text, "\n\n%s\n间隔：每 %d 分钟\n下次：%s", ticker.Name, ticker.IntervalMinutes, chatcommands.TickerTime(ticker.NextAt, now))
		if ticker.ExpiresAt == nil {
			text.WriteString("\n到期时间：永久")
		} else {
			fmt.Fprintf(&text, "\n到期：%s", chatcommands.TickerTime(*ticker.ExpiresAt, now))
		}
		text.WriteString("\n" + ticker.Description)
	}
	return text.String(), nil
}

func (work laneWork) kind() string {
	switch {
	case work.timer != nil:
		return "定时器"
	case work.shell != nil:
		return "后台 Shell 完成"
	case work.message.command != "":
		return "/" + string(work.message.command)
	default:
		return "消息"
	}
}

// submitDebug runs with the admission lock held. The asynchronous reply uses
// only the snapshot, never the live lane or the active turn's input.
func (q *inbox) submitDebug(in incoming, key admissionKey) error {
	if !allowsScope(q.cfg, key.scope) || (!in.group && !in.privateAuthorized) {
		return nil
	}
	if q.debugging[key.scope] || len(q.debugging) >= maxActiveChats {
		return errBusy
	}
	snapshot := "当前聊天：空闲\n排队：0"
	if l := q.lanes[key.scope]; l != nil {
		snapshot = fmt.Sprintf("当前聊天：处理中（%s，%s）\n排队：%d", l.active, time.Since(l.started).Truncate(time.Second), len(l.waiting))
	}
	q.seen[key] = struct{}{}
	q.debugging[key.scope] = true
	q.workers.Add(1)
	go func() {
		defer q.workers.Done()
		q.debug(q.ctx, in, snapshot)
		q.mu.Lock()
		defer q.mu.Unlock()
		delete(q.debugging, key.scope)
		q.complete(key)
	}()
	return nil
}

func (b bot) debugCommand(ctx context.Context, in incoming, snapshot string) {
	if b.history == nil || !b.history.authorize(ctx, scopeFor(b.cfg, in)) {
		return
	}
	text := "飞书排障快照\n" + snapshot
	if b.telemetry.BuildVersion != "" {
		text += "\n版本：" + chatcommands.LimitLabel(b.telemetry.BuildVersion, 80)
	}
	_ = b.commandReply(ctx, in, text)
}
