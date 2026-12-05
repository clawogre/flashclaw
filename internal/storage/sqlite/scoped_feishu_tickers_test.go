package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

func TestClaimFeishuTickerTurn(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		memory     bool
	}{
		{name: "private with memory disabled", kind: "p2p"},
		{name: "allowlisted group with memory enabled", kind: "group", memory: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t, filepath.Join(t.TempDir(), "history.sqlite3"))
			if tc.memory {
				s.EnableFeishuEpochs()
			}
			scope := FeishuScope{AppID: "cli_app", UserOpenID: "ou_operator", ChatID: "oc_chat", ChatKind: tc.kind}
			other := scope
			other.UserOpenID = "ou_other"
			key, err := s.ResolveFeishuKey(ctx, scope)
			require.NoError(t, err)
			otherKey, err := s.ResolveFeishuKey(ctx, other)
			require.NoError(t, err)
			require.NotEqual(t, key, otherKey)
			mayClaim := func() bool { return true }
			timers, err := s.BindFeishuTickers(ctx, key, scope, func(_ context.Context, candidate FeishuScope) bool {
				return candidate == scope && mayClaim()
			})
			require.NoError(t, err)

			epochParams := db.ActiveEpochParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)}
			assertNoHistory := func(t *testing.T) {
				t.Helper()
				var turns, epochs int
				require.NoError(t, s.conn.QueryRowContext(ctx, "SELECT count(*) FROM turns").Scan(&turns))
				require.NoError(t, s.conn.QueryRowContext(ctx, "SELECT count(*) FROM context_epochs").Scan(&epochs))
				assert.Zero(t, turns)
				assert.Zero(t, epochs)
			}
			assertNoClaim := func(t *testing.T) {
				t.Helper()
				id, batch, err := timers.ClaimTickerTurn(ctx, key, 1)
				require.NoError(t, err)
				assert.Zero(t, id)
				assert.Empty(t, batch)
			}
			first := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
			insert := func(key conversation.Key, at time.Time, description string) {
				t.Helper()
				require.NoError(t, s.q.InsertTickerEvent(ctx, db.InsertTickerEventParams{
					ChatID: key.ChatID, ThreadID: int64(key.ThreadID), Name: "jobs",
					ScheduledAt: at.UnixNano(), Description: description,
				}))
			}
			assertNoClaim(t)
			assertNoHistory(t)
			insert(otherKey, first, "other operator")
			assertNoClaim(t)
			assertNoHistory(t)
			insert(key, first.Add(time.Minute), "later")
			firstDescription := "untrusted <data>\n\"提醒\""
			insert(key, first, firstDescription)
			events, err := timers.AnnounceTickerEvents(ctx, key, 2)
			require.NoError(t, err)
			require.Len(t, events, 2)
			require.Equal(t, firstDescription, events[0].Description)
			assertEventsPending := func(t *testing.T) {
				t.Helper()
				var pending int
				require.NoError(t, s.conn.QueryRowContext(ctx,
					"SELECT count(*) FROM session_ticker_events WHERE chat_id = ? AND thread_id = ?",
					key.ChatID, key.ThreadID).Scan(&pending))
				assert.Equal(t, len(events), pending)
			}

			for _, invalid := range []struct {
				key   conversation.Key
				limit int
			}{
				{otherKey, 1},
				{key, 0},
				{key, maxPendingTickerEvents + 1},
			} {
				id, batch, err := timers.ClaimTickerTurn(ctx, invalid.key, invalid.limit)
				assert.Error(t, err)
				assert.Zero(t, id)
				assert.Empty(t, batch)
			}
			t.Run("forced insert failure", func(t *testing.T) {
				_, err := s.conn.ExecContext(ctx, `CREATE TRIGGER reject_timer_turn
					BEFORE INSERT ON turns BEGIN
						SELECT RAISE(ABORT, 'test timer turn write failure');
					END`)
				require.NoError(t, err)
				t.Cleanup(func() {
					_, err := s.conn.ExecContext(ctx, "DROP TRIGGER reject_timer_turn")
					assert.NoError(t, err)
				})
				id, batch, err := timers.ClaimTickerTurn(ctx, key, 2)
				require.ErrorContains(t, err, "test timer turn write failure")
				assert.Zero(t, id)
				assert.Empty(t, batch)
				assertNoHistory(t)
				assertEventsPending(t)
			})
			for _, cancelClaim := range []bool{false, true} {
				name := "revoked before commit"
				if cancelClaim {
					name = "canceled before commit"
				}
				t.Run(name, func(t *testing.T) {
					claimCtx, cancel := context.WithCancel(ctx)
					defer cancel()
					defer func() { mayClaim = func() bool { return true } }()
					checks := 0
					mayClaim = func() bool {
						checks++
						if checks == 1 {
							return true
						}
						if cancelClaim {
							cancel()
						}
						return cancelClaim
					}
					id, batch, err := timers.ClaimTickerTurn(claimCtx, key, 2)
					if cancelClaim {
						assert.ErrorIs(t, err, context.Canceled)
					} else {
						assert.ErrorContains(t, err, "unauthorized Feishu timer scope")
					}
					assert.Equal(t, 2, checks)
					assert.Zero(t, id)
					assert.Empty(t, batch)
					assertNoHistory(t)
					assertEventsPending(t)
				})
			}

			var previousID int64
			for i := range events {
				id, batch, err := timers.ClaimTickerTurn(ctx, key, 1)
				require.NoError(t, err)
				require.Greater(t, id, previousID)
				want := conversation.FeishuTickerInput(events[i : i+1])
				assert.Equal(t, want, batch)
				var stored string
				var excluded int
				require.NoError(t, s.conn.QueryRowContext(ctx,
					"SELECT user_text, memory_excluded FROM turns WHERE id = ? AND chat_id = ? AND thread_id = ?",
					id, key.ChatID, key.ThreadID).Scan(&stored, &excluded))
				assert.Equal(t, want, stored)
				epoch, err := s.q.ActiveEpoch(ctx, epochParams)
				if tc.memory {
					require.NoError(t, err)
					assert.Zero(t, excluded)
					assert.Equal(t, previousID, epoch.CurrentVersion)
				} else {
					assert.ErrorIs(t, err, sql.ErrNoRows)
					assert.Equal(t, 1, excluded)
				}
				previousID = id
			}
			assertNoClaim(t)
			if tc.memory {
				epoch, err := s.q.ActiveEpoch(ctx, epochParams)
				require.NoError(t, err)
				assert.Less(t, epoch.CurrentVersion, previousID)
			}
			var count int
			require.NoError(t, s.conn.QueryRowContext(ctx, "SELECT count(*) FROM turns").Scan(&count))
			assert.Equal(t, 2, count)
			remaining, err := s.TakeTickerEvents(ctx, otherKey, 2)
			require.NoError(t, err)
			require.Len(t, remaining, 1)
			assert.Equal(t, "other operator", remaining[0].Description)
		})
	}
}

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
