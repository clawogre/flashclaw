package sqlite

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestTickerOriginUsesNativePersistedToolTurn(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		noAuthor, replace, reset bool
	}{
		{name: "native authored task"},
		{name: "model or event text only", noAuthor: true},
		{name: "external replacement cannot borrow the old origin", replace: true},
		{name: "reset discards old pending events", reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, _ := fixtureStore(t)
			key := conversation.Key{ChatID: -3, ThreadID: 4}
			identity := Identity{Channel: "telegram", Connector: "bot:1", Principal: "2", ChatKind: "group", Chat: "-3", Thread: "topic:4"}
			history, err := store.BindTextHistory(ctx, identity, nil, key, allowFixture, false)
			require.NoError(t, err)
			now := time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)
			var original int64
			command := conversation.TickerCommand{Action: "set", Name: "fixture", Description: "check synthetic work", Interval: "3m", ExpiresIn: "3m"}
			model := sessionHistoryModel{complete: func(request context.Context, _ []conversation.Message) (string, error) {
				original = conversation.PersistedToolTurn(request, key)
				require.Positive(t, original)
				_, err := command.Execute(request, history, key, now)
				require.NoError(t, err)
				return "Scheduled", nil
			}}
			input := conversation.UserInput{Text: "Send the finished report when ready."}
			if !tc.noAuthor {
				input.Authored = &conversation.AuthoredInput{MessageID: "17", Text: input.Text}
			}
			_, err = conversation.New(model, history, key).ReplyWithInput(ctx, input)
			require.NoError(t, err)
			if tc.replace {
				_, err := command.Execute(ctx, history, key, now)
				require.NoError(t, err)
			}
			due := now.Add(3 * time.Minute)
			fired, err := store.FireTickers(ctx, history.scope, due, 1)
			require.NoError(t, err)
			require.Equal(t, 1, fired)
			plans, err := store.ListTickers(ctx, history.scope)
			require.NoError(t, err)
			require.Empty(t, plans, "last occurrence keeps its origin after expiration")
			if tc.reset {
				require.NoError(t, history.ResetContext(ctx, key))
				pending, err := history.HasPendingTickerEvents(ctx, key)
				require.NoError(t, err)
				require.False(t, pending)
				return
			}
			var batch []conversation.TickerEvent
			inputText, commit, err := history.PrepareTickerTurn(func(_ int64, events []conversation.TickerEvent) { batch = events })(ctx, key, 1)
			require.NoError(t, err)
			require.NotNil(t, commit)
			require.Contains(t, inputText, "check synthetic work")
			row, err := commit(ctx)
			require.NoError(t, err)
			require.Greater(t, row, original)
			require.Len(t, batch, 1)
			want := original
			if tc.noAuthor || tc.replace {
				want = 0
			}
			assert.Equal(t, want, batch[0].OriginTurnID)
			encoded, err := json.Marshal(batch[0])
			require.NoError(t, err)
			assert.NotContains(t, string(encoded), "OriginTurnID")
			assert.NotContains(t, string(encoded), "Send the finished report")
		})
	}
}
