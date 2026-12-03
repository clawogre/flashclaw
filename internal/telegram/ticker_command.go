package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func serveTickerCommand(ctx context.Context, b *bot.Bot, key conversation.Key, tickers *topicTickers, logger *zap.Logger) {
	if tickers == nil {
		deliverTurn(ctx, b, key, "context_command", finalReply{text: "当前对话无法查询定时器。"}, nil, "", logger)
		return
	}
	result, err := tickers.manage(ctx, conversation.TickerCommand{Action: "list"})
	var reply string
	switch {
	case errors.Is(err, conversation.ErrHistory):
		turnID := rand.Text()
		deliverTurn(ctx, b, key, "context_command", finalReply{}, err, turnID, logger.With(zap.String("turn_id", turnID)))
		return
	case err != nil:
		reply = "无法查询定时器。"
	case len(result.Tickers) == 0:
		reply = "当前话题没有定时器。"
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
