package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
)

func serveTickerCommand(ctx context.Context, b *bot.Bot, key conversation.Key, tickers *topicTickers, logger *zap.Logger) {
	if tickers == nil {
		deliverTurn(ctx, b, key, "context_command", finalReply{text: "当前对话无法查询定时器。"}, nil, "", logger)
		return
	}
	now := tickers.now()
	cmd := conversation.TickerCommand{Action: "list"}
	result, err := cmd.Execute(ctx, tickers.store, tickers.key, now)
	var reply finalReply
	switch {
	case errors.Is(err, conversation.ErrHistory):
		turnID := generatedid.New(generatedid.Turn)
		deliverTurn(ctx, b, key, "context_command", finalReply{}, err, turnID, logger.With(zap.String("turn_id", turnID)))
		return
	case err != nil:
		reply.text = "无法查询定时器。"
	case len(result.Tickers) == 0:
		reply.text = "当前话题没有定时器。"
	default:
		reply = formatTickerList(result.Tickers, now)
	}
	deliverTurn(ctx, b, key, "context_command", reply, nil, "", logger)
}

func formatTickerList(tickers []conversation.Ticker, now time.Time) finalReply {
	const dateLayout = "2006-01-02"
	today := now.In(beijingLocation).Format(dateLayout)
	formatTime := func(at time.Time) string {
		at = at.In(beijingLocation)
		if at.Format(dateLayout) == today {
			return at.Format("今天 15:04")
		}
		return at.Format(dateLayout + " 15:04")
	}

	var text strings.Builder
	fmt.Fprintf(&text, "🗓️ 当前话题的定时器（%d 个）", len(tickers))
	// Eight entries with 200 astral characters each still fit in one message.
	entities := make([]models.MessageEntity, 0, len(tickers))
	for _, ticker := range tickers {
		fmt.Fprintf(&text, "\n\n%s\n间隔：每 %d 分钟\n下次：%s\n",
			ticker.Name, ticker.IntervalMinutes, formatTime(ticker.NextAt))
		if ticker.ExpiresAt == nil {
			text.WriteString("到期时间：永久\n\n")
		} else {
			fmt.Fprintf(&text, "到期：%s\n\n", formatTime(*ticker.ExpiresAt))
		}
		entities = append(entities, models.MessageEntity{
			Type:   models.MessageEntityTypeExpandableBlockquote,
			Offset: utf16Units(text.String()),
			Length: utf16Units(ticker.Description),
		})
		text.WriteString(ticker.Description)
	}
	return finalReply{text: text.String(), entities: entities}
}
