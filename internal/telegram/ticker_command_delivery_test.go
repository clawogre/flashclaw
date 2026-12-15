package telegram

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

func TestTelegramTickerCommandAuthorityAndDelivery(t *testing.T) {
	type invocation struct{ command, sessionID string }
	runs := make(chan invocation, 2)
	stdout := strings.Repeat("x", 6<<10)
	database, channels := storetest.Open(t, t.TempDir(), sqlite.WithTickerCommandRunner(
		func(_ context.Context, command, sessionID string) (conversation.TickerCommandResult, error) {
			runs <- invocation{command: command, sessionID: sessionID}
			code := 7
			return conversation.TickerCommandResult{Status: string(conversation.ShellExited), StartedAt: time.Now().UTC(),
				Stdout: stdout, ExitCode: &code}, nil
		}))
	lane := bindTestLane(t, database, channels, tickerTestKey)
	expectedID, err := conversation.SessionIDFor(lane.Session.WithSessionID(t.Context()), lane.Key)
	require.NoError(t, err)
	otherKey := tickerTestKey
	otherKey.ThreadID++
	other := bindTestLane(t, database, channels, otherKey)
	otherID, err := conversation.SessionIDFor(other.Session.WithSessionID(t.Context()), other.Key)
	require.NoError(t, err)
	require.NotEqual(t, expectedID, otherID)
	ctx, requests, provider := tickerTestModel(t, "openai")
	queue, outputs, tickers := startTickerTopic(t, ctx, provider, lane.History, lane.History)
	const request = "Run the synthetic command in three minutes"
	require.True(t, queue.enqueue(incoming{messageID: 1, directText: true, text: request, artifactBody: request}))
	first := waitTicker(t, ctx, requests)
	const args = `{"action":"set","name":"shell","interval":"3m","expires_in":"3m","description":"synthetic fixture","command":"  synthetic-telegram-command\n# *fixture*  "}`
	first.reply <- tickerTestResponse{calls: []tickerTestCall{{"set", "manage_ticker", args}}}
	second := waitTicker(t, ctx, requests)
	require.Contains(t, shellFixtureToolResult(t, second, "set"), `"interval_minutes":3`)
	var result conversation.TickerResult
	require.NoError(t, json.Unmarshal([]byte(shellFixtureToolResult(t, second, "set")), &result))
	require.Len(t, result.Tickers, 1)
	saved := result.Tickers[0]
	require.Equal(t, new("  synthetic-telegram-command\n# *fixture*  "), saved.Command)
	second.reply <- tickerTestResponse{text: "timer set"}
	tickerProgressBeforeReply(t, ctx, outputs, "timer set")
	require.Empty(t, runs)
	_, history := loadContextTestTurns(t, lane.History, tickerTestKey)
	require.Len(t, history, 1)
	require.Len(t, history[0].ToolRounds, 1)
	require.Equal(t, args, history[0].ToolRounds[0].Calls[0].Arguments)
	require.True(t, queue.enqueue(incoming{command: commandTicker}))
	list := waitTicker(t, ctx, outputs)
	require.Equal(t, "sendMessage", list.method)
	require.Empty(t, list.form.Get("parse_mode"))
	require.Contains(t, list.form.Get("text"), *saved.Command)
	lane.fire(t, ctx, tickerTestStart.Add(3*time.Minute), 1, 1)
	events, err := database.TickerEvents(ctx, lane.scope, 1, false)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, history[0].ID, events[0].OriginTurnID, "native timer dispatch must retain its authored origin")
	tickers.notify()
	timer := waitTicker(t, ctx, requests)
	require.Equal(t, invocation{command: *saved.Command, sessionID: expectedID}, waitTicker(t, ctx, runs))
	require.Contains(t, timer.items[len(timer.items)-1].text, stdout)
	require.Contains(t, timer.items[len(timer.items)-1].text, `"exit_code":7`)
	timer.reply <- tickerTestResponse{calls: []tickerTestCall{{"repeat", "manage_ticker", args}}}
	retry := waitTicker(t, ctx, requests)
	require.Contains(t, shellFixtureToolResult(t, retry, "repeat"), `"command":`)
	retry.reply <- tickerTestResponse{text: "timer processed"}
	tickerProgressBeforeReply(t, ctx, outputs, "timer processed")
	require.Empty(t, runs)
}
