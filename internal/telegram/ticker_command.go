package telegram

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"go.uber.org/zap"

	"flashclaw/internal/chatcommands"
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
	result, err := tickers.manage(ctx, cmd)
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
		if len(reply.entities) == 0 {
			for part := range chatcommands.TickerReplyParts(reply.text) {
				if !deliverTurn(ctx, b, key, "context_command", finalReply{text: part}, nil, "", logger) {
					break
				}
			}
			return
		}
	}
	deliverTurn(ctx, b, key, "context_command", reply, nil, "", logger)
}

func formatTickerList(tickers []conversation.Ticker, now time.Time) finalReply {
	plain := slices.ContainsFunc(tickers, func(ticker conversation.Ticker) bool { return ticker.Command != nil })
	var text strings.Builder
	fmt.Fprintf(&text, "🗓️ 当前话题的定时器（%d 个）", len(tickers))
	// Eight entries with 200 astral characters each still fit in one message.
	entities := make([]models.MessageEntity, 0, len(tickers))
	for _, ticker := range tickers {
		fmt.Fprintf(&text, "\n\n%s\n间隔：每 %s\n下次：%s\n",
			ticker.Name, chatcommands.TickerInterval(ticker.Interval()), chatcommands.TickerScheduledTime(ticker.NextAt, now, ticker.Interval()))
		if ticker.ExpiresAt == nil {
			text.WriteString("到期时间：永久\n\n")
		} else {
			fmt.Fprintf(&text, "到期：%s\n\n", chatcommands.TickerScheduledTime(*ticker.ExpiresAt, now, ticker.Interval()))
		}
		if !plain {
			entities = append(entities, models.MessageEntity{
				Type:   models.MessageEntityTypeExpandableBlockquote,
				Offset: utf16Units(text.String()),
				Length: utf16Units(ticker.Description),
			})
		}
		text.WriteString(ticker.Description)
		chatcommands.AppendTickerCommand(&text, ticker)
	}
	return finalReply{text: text.String(), entities: entities}
}
