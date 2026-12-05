package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
)

func TestScopedFeishuTickers(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	first := start.Add(5 * time.Minute)
	restart := start.Add(20 * time.Minute)
	private := FeishuScope{AppID: "cli_app", UserOpenID: "ou_operator", ChatID: "oc_private", ChatKind: "p2p"}
	group := FeishuScope{AppID: private.AppID, UserOpenID: private.UserOpenID, ChatID: "oc_group", ChatKind: "group"}
	unlisted := FeishuScope{AppID: private.AppID, UserOpenID: private.UserOpenID, ChatID: private.ChatID, ChatKind: "group"}
	otherApp, otherOperator := private, private
	otherApp.AppID = "cli_other"
	otherOperator.UserOpenID = "ou_other"
	allowedGroup := true
	var checked []FeishuScope
	authorize := func(_ context.Context, scope FeishuScope) bool {
		checked = append(checked, scope)
		return scope.AppID == private.AppID && scope.UserOpenID == private.UserOpenID &&
			(scope.ChatKind == "p2p" || allowedGroup && scope == group)
	}
	telegramKey := conversation.Key{ChatID: -123, ThreadID: 7}
	keys := make(map[FeishuScope]conversation.Key)
	ticker := conversation.Ticker{Name: "jobs", IntervalMinutes: 5, NextAt: first}

	t.Run("ticker commands", func(t *testing.T) {
		s := openTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
		groupKey, err := s.ResolveFeishuKey(ctx, group)
		require.NoError(t, err)
		groupTimers, err := s.BindFeishuTickers(ctx, groupKey, group, authorize)
		require.NoError(t, err)
		privateKey, err := s.ResolveFeishuKey(ctx, private)
		require.NoError(t, err)
		privateTimers, err := s.BindFeishuTickers(ctx, privateKey, private, authorize)
		require.NoError(t, err)

		set := conversation.TickerCommand{
			Action: "set", Name: "stretch", Interval: "5m", ExpiresIn: "20m",
			Description: "Stretch break",
		}
		otherSet := set
		otherSet.Description = "Water break"
		other, err := otherSet.Execute(ctx, privateTimers, privateKey, start)
		require.NoError(t, err)

		invalid := set
		invalid.Interval = "2m"
		_, err = invalid.Execute(ctx, groupTimers, groupKey, start)
		assert.ErrorContains(t, err, "interval must be 3m–30d")
		allowedGroup = false
		_, err = set.Execute(ctx, groupTimers, groupKey, start)
		allowedGroup = true
		assert.ErrorIs(t, err, conversation.ErrHistory)
		assert.ErrorContains(t, err, "save timer: unauthorized Feishu timer scope")

		list := conversation.TickerCommand{Action: "list"}
		result, err := list.Execute(ctx, groupTimers, groupKey, start)
		require.NoError(t, err)
		assert.Empty(t, result.Tickers)

		expires := restart
		want := []conversation.Ticker{{
			Name: set.Name, Description: set.Description, IntervalMinutes: 5,
			NextAt: first, ExpiresAt: &expires,
		}}
		result, err = set.Execute(ctx, groupTimers, groupKey, start)
		require.NoError(t, err)
		assert.Equal(t, want, result.Tickers)
		result, err = list.Execute(ctx, groupTimers, groupKey, start)
		require.NoError(t, err)
		assert.Equal(t, want, result.Tickers)

		stop := conversation.TickerCommand{Action: "remove", Name: set.Name}
		_, err = stop.Execute(ctx, groupTimers, groupKey, start)
		require.NoError(t, err)
		result, err = list.Execute(ctx, groupTimers, groupKey, start)
		require.NoError(t, err)
		assert.Empty(t, result.Tickers)
		result, err = list.Execute(ctx, privateTimers, privateKey, start)
		require.NoError(t, err)
		assert.Equal(t, other.Tickers, result.Tickers)
	})

	t.Run("bind fire and discover", func(t *testing.T) {
		s := openTestStore(t, path)
		// Put a denied mapping first to exercise progress through an empty page.
		for _, scope := range []FeishuScope{unlisted, private, otherApp, otherOperator, group} {
			key, err := s.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			keys[scope] = key
			schedule := ticker
			schedule.Description = scope.AppID + "/" + scope.UserOpenID + "/" + scope.ChatKind
			if scope == private || scope == group {
				bound, err := s.BindFeishuTickers(ctx, key, scope, authorize)
				require.NoError(t, err)
				require.NoError(t, bound.SetTicker(ctx, key, schedule))
				list, err := bound.ListTickers(ctx, key, start)
				require.NoError(t, err)
				require.Equal(t, []conversation.Ticker{schedule}, list)
			} else {
				require.NoError(t, s.SetTicker(ctx, key, schedule))
			}
		}
		require.NoError(t, s.SetTicker(ctx, telegramKey, ticker))

		for _, key := range []conversation.Key{keys[group], keys[unlisted], keys[otherApp], keys[otherOperator], telegramKey, {}, {ThreadID: -1000}} {
			_, err := s.BindFeishuTickers(ctx, key, private, authorize)
			assert.Error(t, err, "key %+v", key)
		}
		_, err := s.BindFeishuTickers(ctx, keys[unlisted], unlisted, authorize)
		require.Error(t, err)
		_, err = s.BindFeishuTickers(ctx, keys[private], private, nil)
		require.Error(t, err)

		bound, err := s.BindFeishuTickers(ctx, keys[private], private, authorize)
		require.NoError(t, err)
		n, err := bound.FireTickers(ctx, first, 8)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		events, err := bound.AnnounceTickerEvents(ctx, keys[private], 8)
		require.NoError(t, err)
		require.Len(t, events, 1)

		checked = nil
		var candidates []FeishuMapping
		var cursor int64
		for i := range 4 {
			page, next, err := s.ListFeishuTickerCandidates(ctx, private.AppID, private.UserOpenID, cursor, 1, first, authorize)
			require.NoError(t, err)
			if i == 0 {
				assert.Empty(t, page)
			}
			candidates = append(candidates, page...)
			if i < 3 {
				require.Greater(t, next, cursor)
			} else {
				require.Zero(t, next)
			}
			cursor = next
		}
		assert.Equal(t, []FeishuMapping{{Key: keys[private], Scope: private}, {Key: keys[group], Scope: group}}, candidates)
		assert.Equal(t, []FeishuScope{unlisted, private, group}, checked)
	})

	t.Run("recover claim and remove", func(t *testing.T) {
		s := openTestStore(t, path)
		key := keys[private]
		bound, err := s.BindFeishuTickers(ctx, key, private, authorize)
		require.NoError(t, err)
		pending, err := bound.ResumeTickers(ctx, restart)
		require.NoError(t, err)
		assert.True(t, pending)
		list, err := bound.ListTickers(ctx, key, restart)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, restart.Add(5*time.Minute), list[0].NextAt)
		n, err := bound.FireTickers(ctx, restart, 8)
		require.NoError(t, err)
		assert.Zero(t, n)

		for _, other := range []conversation.Key{keys[group], keys[unlisted], keys[otherApp], keys[otherOperator], telegramKey} {
			list, err := s.ListTickers(ctx, other, restart)
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, first, list[0].NextAt, "key %+v", other)
			pending, err := s.HasPendingTickerEvents(ctx, other)
			require.NoError(t, err)
			assert.False(t, pending, "key %+v", other)
		}

		removed, err := bound.RemoveTicker(ctx, key, ticker.Name)
		require.NoError(t, err)
		assert.True(t, removed)
		removed, err = bound.RemoveTicker(ctx, key, ticker.Name)
		require.NoError(t, err)
		assert.False(t, removed)
		n, err = bound.FireTickers(ctx, restart.Add(time.Hour), 8)
		require.NoError(t, err)
		assert.Zero(t, n)
		events, err := bound.TakeTickerEvents(ctx, key, 8)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.True(t, events[0].Announced)
		assert.Equal(t, first, events[0].ScheduledAt)
		assert.Equal(t, "cli_app/ou_operator/p2p", events[0].Description)
		pending, err = bound.ResumeTickers(ctx, restart.Add(time.Hour))
		require.NoError(t, err)
		assert.False(t, pending)

		groupKey := keys[group]
		groupTimers, err := s.BindFeishuTickers(ctx, groupKey, group, authorize)
		require.NoError(t, err)
		n, err = groupTimers.FireTickers(ctx, first, 8)
		require.NoError(t, err)
		require.Equal(t, 1, n)

		t.Run("wrong key and revoked access", func(t *testing.T) {
			keyed := map[string]func(conversation.Key) error{
				"list": func(key conversation.Key) error { _, err := groupTimers.ListTickers(ctx, key, first); return err },
				"set":  func(key conversation.Key) error { return groupTimers.SetTicker(ctx, key, ticker) },
				"remove": func(key conversation.Key) error {
					_, err := groupTimers.RemoveTicker(ctx, key, ticker.Name)
					return err
				},
				"pending":  func(key conversation.Key) error { _, err := groupTimers.HasPendingTickerEvents(ctx, key); return err },
				"announce": func(key conversation.Key) error { _, err := groupTimers.AnnounceTickerEvents(ctx, key, 8); return err },
				"claim":    func(key conversation.Key) error { _, err := groupTimers.TakeTickerEvents(ctx, key, 8); return err },
			}
			for name, call := range keyed {
				assert.Error(t, call(key), name)
			}
			allowedGroup = false
			for name, call := range keyed {
				assert.Error(t, call(groupKey), name)
			}
			_, err := groupTimers.ResumeTickers(ctx, restart)
			assert.Error(t, err)
			_, err = groupTimers.FireTickers(ctx, restart, 8)
			assert.Error(t, err)
			page, next, err := s.ListFeishuTickerCandidates(ctx, private.AppID, private.UserOpenID, 0, 32, restart, authorize)
			require.NoError(t, err)
			assert.Empty(t, page)
			assert.Zero(t, next)
		})

		allowedGroup = true
		list, err = groupTimers.ListTickers(ctx, groupKey, restart)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, first.Add(5*time.Minute), list[0].NextAt)
		pending, err = groupTimers.ResumeTickers(ctx, restart)
		require.NoError(t, err)
		assert.True(t, pending)
		events, err = groupTimers.TakeTickerEvents(ctx, groupKey, 8)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.False(t, events[0].Announced)
		assert.Equal(t, first, events[0].ScheduledAt)
		assert.Equal(t, "cli_app/ou_operator/group", events[0].Description)
		removed, err = groupTimers.RemoveTicker(ctx, groupKey, ticker.Name)
		require.NoError(t, err)
		assert.True(t, removed)
		events, err = groupTimers.TakeTickerEvents(ctx, groupKey, 8)
		require.NoError(t, err)
		assert.Empty(t, events)
	})
}
