package sqlite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestPruneTelegramGroupTimers(t *testing.T) {
	store, _ := fixtureStore(t)
	ctx := t.Context()
	channels := NewChannels(store, MediaRoots{})

	base := Identity{Channel: "telegram", Connector: "connection", Principal: "owner",
		ChatKind: "group", Chat: "removed", Thread: "topic:99"}
	allowed, otherConnector, otherPrincipal, private, feishu := base, base, base, base, base
	allowed.Chat = "allowed"
	otherConnector.Connector = "other"
	otherPrincipal.Principal = "other"
	private.ChatKind = "private"
	feishu.Channel = "feishu"

	cases := []struct {
		key  Identity
		keep bool
	}{
		{base, false},
		{allowed, true},
		{otherConnector, true},
		{otherPrincipal, true},
		{private, true},
		{feishu, true},
	}
	scopes := make([]Scope, 0, len(cases))
	for _, tc := range cases {
		scope, err := store.Resolve(ctx, tc.key, nil, allowFixture)
		require.NoError(t, err)
		scopes = append(scopes, scope)
		require.NoError(t, store.SetTicker(ctx, scope, conversation.Ticker{
			Name: "timer", Description: "reminder", IntervalMinutes: 3, NextAt: fixtureTime,
		}))
		fired, err := store.FireTickers(ctx, scope, fixtureTime, 1)
		require.NoError(t, err)
		require.Equal(t, 1, fired)
	}

	require.NoError(t, channels.PruneTelegramGroupTimers(ctx, base.Connector, base.Principal, []string{allowed.Chat}))
	for i, tc := range cases {
		plans, err := store.ListTickers(ctx, scopes[i])
		require.NoError(t, err)
		events, err := store.TickerEvents(ctx, scopes[i], 1, false)
		require.NoError(t, err)
		want := 0
		if tc.keep {
			want = 1
		}
		assert.Len(t, plans, want, "ticker plans for %+v", tc.key)
		assert.Len(t, events, want, "ticker events for %+v", tc.key)
	}
}
