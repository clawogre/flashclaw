package telegram

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestTelegramTimerFileLogLinksClaimModelAndReplyReceipt(t *testing.T) {
	database, channels := storetest.Open(t, t.TempDir())
	lane := bindTestLane(t, database, channels, tickerTestKey)
	ctx, requests, provider := tickerTestModel(t, "openai")
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, daily.Close()) })
	ctx = servicelog.WithLogger(ctx, daily.Logger())
	_, outputs, tickers := startTickerTopic(t, ctx, provider, lane.History, lane.History)
	due := tickerTestStart.Add(3 * time.Minute)
	require.NoError(t, lane.History.SetTicker(ctx, tickerTestKey, conversation.Ticker{
		Name: "fixture", Description: "synthetic due event", NextAt: due, IntervalMinutes: 3, ExpiresAt: &due,
	}))
	pollTestTicker(t, ctx, lane, tickers, due)
	request := waitTicker(t, ctx, requests)
	require.NotEmpty(t, request.items)
	assert.Contains(t, request.items[len(request.items)-1].text, "synthetic due event")
	request.reply <- tickerTestResponse{text: "timer complete"}
	tickerProgressBeforeReply(t, ctx, outputs, "timer complete")
	require.Eventually(t, func() bool {
		for _, row := range telegramFileEvents(t, dir, "Telegram final reply delivery") {
			if row["outcome"] == "acknowledged" {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
	claims := telegramFileEvents(t, dir, "ticker event claim finished")
	handoffs := telegramFileEvents(t, dir, "ticker event model handoff")
	dispatches := telegramFileEvents(t, dir, "model request dispatch")
	delivery := telegramFileEvents(t, dir, "Telegram final reply delivery")
	require.Len(t, claims, 1)
	require.Len(t, handoffs, 1)
	require.Len(t, dispatches, 1)
	require.Len(t, delivery, 3)
	assert.Equal(t, true, claims[0]["claimed"])
	require.NotEmpty(t, claims[0]["event_id"])
	assert.Equal(t, claims[0]["event_id"], handoffs[0]["event_id"])
	require.NotEmpty(t, handoffs[0]["request_id"])
	assert.Equal(t, handoffs[0]["request_id"], dispatches[0]["request_id"])
	turn := claims[0]["turn_id"]
	require.NotEmpty(t, turn)
	assert.Equal(t, turn, handoffs[0]["turn_id"])
	receipt := delivery[2]
	assert.Equal(t, turn, receipt["turn_id"])
	assert.Equal(t, "acknowledged", receipt["outcome"])
	assert.EqualValues(t, tickerTestKey.ChatID, receipt["chat_id"])
	assert.EqualValues(t, tickerTestKey.ThreadID, receipt["thread_id"])
	require.NotEmpty(t, receipt["message_id"])
}
