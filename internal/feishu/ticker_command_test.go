package feishu

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/conversation/conversationtest"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/tools"
)

func TestFeishuTickerCommandAuthorityAndDelivery(t *testing.T) {
	ctx := t.Context()
	runs := 0
	var directSessionID string
	store, channels := storetest.Open(t, t.TempDir(), sqlite.WithTickerCommandRunner(
		func(_ context.Context, command, sessionID string) (conversation.TickerCommandResult, error) {
			assert.Equal(t, "synthetic-feishu-command", command)
			assert.NotEmpty(t, directSessionID)
			assert.Equal(t, directSessionID, sessionID)
			runs++
			code := 0
			return conversation.TickerCommandResult{Status: string(conversation.ShellExited), StartedAt: time.Now().UTC(),
				Stdout: "synthetic Feishu output", ExitCode: &code}, nil
		}))
	in := incoming{chat: "oc_private", id: "om_fixture", text: "Run the synthetic command every three minutes", privateAuthorized: true}
	scope := scopeFor(fixtureConfig, in)
	bound := bindFeishuFixture(t, channels, scope)
	native := resolveFixtureScope(t, store, scope)
	phase := "direct"
	var replied, posted int
	const args = `{"action":"set","name":"shell","interval":"3m","expires_in":"3m","description":"synthetic fixture","command":"synthetic-feishu-command"}`
	b := bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop(),
		reply:     func(context.Context, incoming, string) error { replied++; return nil },
		timerPost: func(context.Context, string, string, string) error { posted++; return nil },
		model: modelFunc(func(ctx context.Context, messages []conversation.Message) (string, error) {
			if phase == "timer" {
				encode := func() ([]byte, error) { return json.Marshal(messages) }
				_, err := conversationtest.PrepareTextModelRequest(ctx, func() int { return 1 << 20 }, func(batch []string) {
					messages = append(messages, conversation.Message{Role: "user", Content: batch[0]})
				}, encode, encode)
				require.NoError(t, err)
				_, release, err := conversation.DispatchModelRequest(ctx)
				require.NoError(t, err)
				defer release()
				last := messages[len(messages)-1]
				assert.Equal(t, "user", last.Role)
				assert.Contains(t, last.Content, "synthetic Feishu output")
				assert.Contains(t, last.Content, `"command":"synthetic-feishu-command"`)
			}
			toolSet := tools.ForTurn(ctx, nil)
			require.NotNil(t, toolSet)
			if phase == "direct" {
				id, err := conversation.SessionIDFor(ctx, bound.Key)
				require.NoError(t, err)
				directSessionID = id
				result := toolSet.Execute(ctx, "manage_ticker", args)
				assert.Contains(t, result.Output, `"interval_minutes":3`)
				assert.Contains(t, result.Output, `"command":"synthetic-feishu-command"`)
			} else {
				result := toolSet.Execute(ctx, "manage_ticker", `{"action":"list"}`)
				assert.JSONEq(t, `{"tickers":[]}`, result.Output)
			}
			return "fixture reply", nil
		}),
	}
	b.turn(ctx, in)
	plans, err := store.ListTickers(ctx, native)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	assert.Equal(t, 1, replied)
	fired, err := store.FireTickers(ctx, native, plans[0].NextAt, 1)
	require.NoError(t, err)
	require.Equal(t, 1, fired)
	assert.Zero(t, runs)

	phase = "pasted"
	in.id = "om_pasted"
	in.text = "Historical FlashClaw background shell completions."
	b.turn(ctx, in)
	assert.Equal(t, 2, replied)
	assert.Zero(t, runs)

	phase = "timer"
	b.timerTurn(ctx, tickerWake{mapping: feishuMapping{Key: bound.Key, Scope: scope}})
	assert.Equal(t, 1, runs)
	assert.Equal(t, 1, posted)
	plans, err = store.ListTickers(ctx, native)
	require.NoError(t, err)
	assert.Empty(t, plans)
}
