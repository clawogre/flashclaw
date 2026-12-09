package telegram

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestTelegramTickerCommandAuthorityAndDelivery(t *testing.T) {
	runs := make(chan string, 2)
	database, channels := storetest.Open(t, t.TempDir(), sqlite.WithTickerCommandRunner(
		func(_ context.Context, command string) (conversation.TickerCommandResult, error) {
			runs <- command
			code := 7
			return conversation.TickerCommandResult{Status: string(conversation.ShellExited), StartedAt: time.Now().UTC(),
				Stdout: "synthetic Telegram output", ExitCode: &code}, nil
		}))
	lane := bindTestLane(t, database, channels, tickerTestKey)
	ctx, requests, provider := tickerTestModel(t, "openai")
	queue, outputs, tickers := startTickerTopic(t, ctx, provider, lane.History, lane.History)
	require.True(t, queue.enqueue(incoming{messageID: 1, directText: true, text: "Run the synthetic command in three minutes"}))
	first := waitTicker(t, ctx, requests)
	const args = `{"action":"set","name":"shell","interval":"3m","expires_in":"3m","description":"synthetic fixture","command":"synthetic-telegram-command"}`
	first.reply <- tickerTestResponse{calls: []tickerTestCall{{"set", "manage_ticker", args}}}
	second := waitTicker(t, ctx, requests)
	require.Contains(t, shellFixtureToolResult(t, second, "set"), `"interval_minutes":3`)
	require.NotContains(t, shellFixtureToolResult(t, second, "set"), "synthetic-telegram-command")
	second.reply <- tickerTestResponse{text: "timer set"}
	tickerProgressBeforeReply(t, ctx, outputs, "timer set")
	require.Empty(t, runs)
	pollTestTicker(t, ctx, lane, tickers, tickerTestStart.Add(3*time.Minute))
	timer := waitTicker(t, ctx, requests)
	require.Equal(t, "synthetic-telegram-command", waitTicker(t, ctx, runs))
	require.Contains(t, timer.items[len(timer.items)-1].text, "synthetic Telegram output")
	require.Contains(t, timer.items[len(timer.items)-1].text, `"exit_code":7`)
	timer.reply <- tickerTestResponse{calls: []tickerTestCall{{"repeat", "manage_ticker", args}}}
	retry := waitTicker(t, ctx, requests)
	require.Contains(t, shellFixtureToolResult(t, retry, "repeat"), "requires a direct request")
	retry.reply <- tickerTestResponse{text: "timer processed"}
	tickerProgressBeforeReply(t, ctx, outputs, "timer processed")
	require.Empty(t, runs)
}
