package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

const tickerUsage = "用法\n/ticker [list]\n/ticker set <名称> <间隔> <有效期> <任务描述>\n/ticker remove <名称>\n例如 /ticker set check 5m 2h 检查任务是否完成"

// The SDK already matched the addressed bot. The leading command token is
// ASCII, so its UTF-16 length is also its byte length. Format within the
// description is handled as plain text.
func tickerArguments(m *models.Message) (string, bool) {
	if m.ForwardOrigin != nil {
		return "", false
	}
	for _, e := range m.Entities {
		if e.Type == models.MessageEntityTypeBotCommand && e.Offset == 0 && e.Length >= len("/ticker") && e.Length <= len(m.Text) {
			for _, other := range m.Entities {
				if other != e && other.Offset < e.Length {
					return "", false
				}
			}
			args := m.Text[e.Length:]
			trimmed := strings.TrimLeftFunc(args, unicode.IsSpace)
			if args == "" || args != trimmed {
				return strings.TrimSpace(trimmed), true
			}
		}
	}
	return "", false
}

func tickerWord(s string) (word, rest string) {
	if i := strings.IndexFunc(s, unicode.IsSpace); i >= 0 {
		return s[:i], strings.TrimSpace(s[i:])
	}
	return s, ""
}

func parseTickerCommand(args string) conversation.TickerCommand {
	action, rest := tickerWord(args)
	cmd := conversation.TickerCommand{Action: action}
	switch action {
	case "":
		cmd.Action = "list"
	case "list", "remove":
		cmd.Name = rest
	case "set":
		cmd.Name, rest = tickerWord(rest)
		cmd.Interval, rest = tickerWord(rest)
		cmd.ExpiresIn, cmd.Description = tickerWord(rest)
	}
	return cmd
}

func serveTickerCommand(ctx context.Context, b *bot.Bot, key conversation.Key, args string, tickers *topicTickers, logger *zap.Logger) {
	if tickers == nil {
		deliverTurn(ctx, b, key, "context_command", finalReply{text: "当前对话无法管理定时器。"}, nil, "", logger)
		return
	}
	cmd := parseTickerCommand(args)
	result, err := tickers.manage(ctx, cmd)
	var reply string
	switch {
	case errors.Is(err, conversation.ErrHistory):
		turnID := rand.Text()
		deliverTurn(ctx, b, key, "context_command", finalReply{}, err, turnID, logger.With(zap.String("turn_id", turnID)))
		return
	case err != nil:
		reply = "定时器命令无效\n" + err.Error() + "\n\n" + tickerUsage
	case cmd.Action == "set":
		reply = "已设置定时器 " + cmd.Name + "\n\n" + formatTicker(result.Tickers[0])
	case cmd.Action == "remove":
		reply = "已移除定时器 " + cmd.Name
	case len(result.Tickers) == 0:
		reply = "当前话题没有定时器。\n\n" + tickerUsage
	default:
		var text strings.Builder
		text.WriteString("当前话题的定时器")
		for _, ticker := range result.Tickers {
			text.WriteString("\n\n")
			text.WriteString(formatTicker(ticker))
		}
		reply = text.String()
	}
	deliverTurn(ctx, b, key, "context_command", finalReply{text: reply}, nil, "", logger)
}

func formatTicker(ticker conversation.Ticker) string {
	return fmt.Sprintf("%s · %dm · %s\n下次 %s · 到期 %s", ticker.Name, ticker.IntervalMinutes, ticker.Description,
		ticker.NextAt.Format(time.RFC3339), ticker.ExpiresAt.Format(time.RFC3339))
}
