package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

func TestClaimFeishuTickerTurnInputs(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "history.sqlite3"))
	scope := FeishuScope{AppID: "cli_app", UserOpenID: "ou_operator", ChatID: "oc_group", ChatKind: "group"}
	otherScope := scope
	otherScope.ChatID = "oc_other"
	key, err := s.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	otherKey, err := s.ResolveFeishuKey(ctx, otherScope)
	require.NoError(t, err)
	require.NotEqual(t, key, otherKey)

	authorize := func(context.Context, FeishuScope) bool { return true }
	timers, err := s.BindFeishuTickers(ctx, key, scope, func(ctx context.Context, scope FeishuScope) bool {
		return authorize(ctx, scope)
	})
	require.NoError(t, err)
	turnID, err := s.BeginTurn(ctx, key, "question")
	require.NoError(t, err)
	otherID, err := s.BeginTurn(ctx, otherKey, "other question")
	require.NoError(t, err)
	completedID, err := s.BeginTurn(ctx, key, "completed question")
	require.NoError(t, err)
	require.NoError(t, s.FinishTurn(ctx, key, completedID, "answer"))
	silentID, err := s.BeginTurn(ctx, key, "silent question")
	require.NoError(t, err)
	roundID, err := s.SaveToolRound(ctx, key, silentID, "", []conversation.ToolCall{
		{ID: "call_silent", Name: "do_nothing", Arguments: "{}"},
	})
	require.NoError(t, err)
	require.NoError(t, s.SaveToolResult(ctx, key, silentID, roundID, 0, `{"status":"handled"}`))

	assertInput := func(t *testing.T, key conversation.Key, id int64, want string) {
		t.Helper()
		turns, err := s.NewestTurns(ctx, key, id-1, id, 1)
		require.NoError(t, err)
		require.Len(t, turns, 1)
		assert.Equal(t, want, turns[0].User)
	}
	first := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	insert := func(key conversation.Key, at time.Time, description string) {
		t.Helper()
		require.NoError(t, s.q.InsertTickerEvent(ctx, db.InsertTickerEventParams{
			ChatID: key.ChatID, ThreadID: int64(key.ThreadID), Name: "jobs",
			ScheduledAt: at.UnixNano(), Description: description,
		}))
	}
	insert(key, first.Add(time.Minute), "later")
	insert(key, first, "earlier")
	insert(key, first, "same deadline")
	insert(otherKey, first, "other mapping")
	events, err := timers.AnnounceTickerEvents(ctx, key, 8)
	require.NoError(t, err)
	require.Len(t, events, 3)
	require.Equal(t, "earlier", events[0].Description)
	require.Equal(t, "same deadline", events[1].Description)
	require.Equal(t, "later", events[2].Description)
	want := conversation.FeishuTickerInput(events)

	for _, tc := range []struct {
		name  string
		key   conversation.Key
		id    int64
		limit int
	}{
		{"wrong key", otherKey, otherID, 8},
		{"wrong mapping turn", key, otherID, 8},
		{"completed turn", key, completedID, 8},
		{"silently completed turn", key, silentID, 8},
		{"missing turn", key, silentID + 1, 8},
		{"invalid turn ID", key, 0, 8},
		{"zero limit", key, turnID, 0},
		{"oversized limit", key, turnID, maxPendingTickerEvents + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch, err := timers.ClaimTurnInputs(ctx, tc.key, tc.id, tc.limit)
			assert.Error(t, err)
			assert.Empty(t, batch)
		})
	}

	t.Run("history write fails", func(t *testing.T) {
		_, err := s.conn.ExecContext(ctx, `CREATE TRIGGER reject_turn_input
			BEFORE UPDATE OF user_text ON turns BEGIN
				SELECT RAISE(ABORT, 'test history write failure');
			END`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := s.conn.ExecContext(ctx, "DROP TRIGGER reject_turn_input")
			assert.NoError(t, err)
		})
		batch, err := timers.ClaimTurnInputs(ctx, key, turnID, 8)
		require.ErrorContains(t, err, "test history write failure")
		assert.Empty(t, batch)
	})

	t.Run("revoked before commit", func(t *testing.T) {
		defer func() { authorize = func(context.Context, FeishuScope) bool { return true } }()
		checks := 0
		authorize = func(context.Context, FeishuScope) bool {
			checks++
			return checks == 1
		}
		batch, err := timers.ClaimTurnInputs(ctx, key, turnID, 8)
		assert.Error(t, err)
		assert.Empty(t, batch)
		assert.Equal(t, 2, checks)
		assertInput(t, key, turnID, "question")
	})

	t.Run("canceled before commit", func(t *testing.T) {
		defer func() { authorize = func(context.Context, FeishuScope) bool { return true } }()
		claimCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		checks := 0
		authorize = func(context.Context, FeishuScope) bool {
			checks++
			if checks == 2 {
				cancel()
			}
			return true
		}
		batch, err := timers.ClaimTurnInputs(claimCtx, key, turnID, 8)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, batch)
		assertInput(t, key, turnID, "question")
	})

	batch, err := timers.ClaimTurnInputs(ctx, key, turnID, 8)
	require.NoError(t, err)
	assert.Equal(t, want, batch)
	batch, err = timers.ClaimTurnInputs(ctx, key, turnID, 8)
	require.NoError(t, err)
	assert.Empty(t, batch)
	assertInput(t, key, turnID, "question\n\n"+want)
	assertInput(t, key, completedID, "completed question")
	assertInput(t, key, silentID, "silent question")
	assertInput(t, otherKey, otherID, "other question")
	remaining, err := s.TakeTickerEvents(ctx, otherKey, 8)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	assert.Equal(t, "other mapping", remaining[0].Description)
}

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

func TestPreparedTickerDispatchComparesBatchAndRollsBack(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "history.sqlite3"))
	scope := FeishuScope{AppID: "cli_app", UserOpenID: "ou_operator", ChatID: "oc_group", ChatKind: "group"}
	key, err := s.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	bound, err := s.BindFeishuTickers(ctx, key, scope, func(context.Context, FeishuScope) bool { return true })
	require.NoError(t, err)
	insert := func(at int64, description string) {
		t.Helper()
		require.NoError(t, s.q.InsertTickerEvent(ctx, db.InsertTickerEventParams{
			ChatID: key.ChatID, ThreadID: int64(key.ThreadID), Name: "fixture", ScheduledAt: at, Description: description,
		}))
	}
	insert(2, "first prepared")
	insert(3, "second prepared")
	original, staleCommit, err := bound.PrepareTickerTurn(ctx, key, 2)
	require.NoError(t, err)
	require.NotNil(t, staleCommit)
	require.Contains(t, original, "first prepared")
	insert(1, "earlier new event")

	id, err := staleCommit(ctx)
	require.ErrorContains(t, err, "batch changed")
	assert.Zero(t, id)
	input, commit, err := bound.PrepareTickerTurn(ctx, key, 3)
	require.NoError(t, err)
	require.NotNil(t, commit)
	assert.Contains(t, input, "earlier new event")
	assert.Contains(t, input, "first prepared")
	assert.Contains(t, input, "second prepared")

	_, err = s.conn.ExecContext(ctx, `CREATE TRIGGER reject_timer_turn BEFORE INSERT ON turns BEGIN SELECT RAISE(ABORT, 'fixture turn failure'); END`)
	require.NoError(t, err)
	id, err = commit(ctx)
	require.ErrorContains(t, err, "fixture turn failure")
	assert.Zero(t, id)
	after, _, err := bound.PrepareTickerTurn(ctx, key, 3)
	require.NoError(t, err)
	assert.Equal(t, input, after)
	state, err := s.LoadContext(ctx, key)
	require.NoError(t, err)
	assert.Zero(t, state.LastID)

	_, err = s.conn.ExecContext(ctx, "DROP TRIGGER reject_timer_turn")
	require.NoError(t, err)
	id, err = commit(ctx)
	require.NoError(t, err)
	require.Positive(t, id)
	duplicate, err := commit(ctx)
	require.ErrorContains(t, err, "batch changed")
	assert.Zero(t, duplicate)
	turns, err := s.NewestTurns(ctx, key, 0, id, 2)
	require.NoError(t, err)
	require.Len(t, turns, 1)
	assert.Equal(t, input, turns[0].User)
	empty, noCommit, err := bound.PrepareTickerTurn(ctx, key, 3)
	require.NoError(t, err)
	assert.Empty(t, empty)
	assert.Nil(t, noCommit)
}
