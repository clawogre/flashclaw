package feishu

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/telegram"
	"flashclaw/internal/timers"
)

const tickerFixtureIntervalMinutes = 3

func TestTickerSchedulerScopedPolling(t *testing.T) {
	store, reader := openTickerFixture(t)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		due := start.Add(time.Second)
		private := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
		group := scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true})
		otherApp, otherOperator := private, private
		otherApp.AppID = "cli_other"
		otherOperator.UserOpenID = "ou_other"
		denied := []sqlite.FeishuMapping{
			setTickerFixture(t, store, otherApp, due),
			setTickerFixture(t, store, otherOperator, due),
		}
		// Put the eligible mappings after a full page of denied mappings.
		for i := range tickerCandidatePage {
			scope := group
			scope.ChatID = fmt.Sprintf("oc_denied%d", i)
			if i == 0 {
				scope.ChatID = private.ChatID
			}
			denied = append(denied, setTickerFixture(t, store, scope, due))
		}
		privateMapping := setTickerFixture(t, store, private, due)
		groupMapping := setTickerFixture(t, store, group, due)
		privateLane := make(chan tickerWake, 1)
		privateLane <- tickerWake{mapping: privateMapping}
		groupLane := make(chan tickerWake, 1)
		source := NewHistory(store, fixtureConfig, zap.NewNop()).tickerSource(func(_ context.Context, wake tickerWake) bool {
			lane := groupLane
			if wake.mapping == privateMapping {
				lane = privateLane
			}
			select {
			case lane <- wake:
				return true
			default:
				return false
			}
		})
		startTickerScheduler(t, start, source)
		synctest.Wait()
		assert.Empty(t, readTickerFixtureEvents(t, reader, groupMapping))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, groupLane, 1)
		assert.Equal(t, groupMapping, (<-groupLane).mapping)
		require.Len(t, privateLane, 1)
		<-privateLane

		// Pending rows are enough to retry a rejected wake on the next sweep.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Len(t, privateLane, 1)
		assert.Equal(t, privateMapping, (<-privateLane).mapping)
		event := conversation.TickerEvent{Name: "reminder", Description: group.ChatID, ScheduledAt: due}
		for _, mapping := range []sqlite.FeishuMapping{privateMapping, groupMapping} {
			assert.Equal(t, []conversation.TickerEvent{event}, readTickerFixtureEvents(t, reader, mapping))
		}
		for _, mapping := range denied {
			assert.Empty(t, readTickerFixtureEvents(t, reader, mapping))
			list, err := store.ListTickers(t.Context(), mapping.Key, time.Now())
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, due, list[0].NextAt)
		}
	})
}

func TestTickerSchedulerRestart(t *testing.T) {
	store, reader := openTickerFixture(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		interval := tickerFixtureIntervalMinutes * time.Minute
		now := time.Now().UTC()
		cutoff := now.Add(-interval)
		before := cutoff.Add(-interval)
		history := NewHistory(store, fixtureConfig, zap.NewNop())
		mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), before)
		bound, err := store.BindFeishuTickers(ctx, mapping.Key, mapping.Scope, history.authorize)
		require.NoError(t, err)
		n, err := bound.FireTickers(ctx, before, 1)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		announced, err := bound.AnnounceTickerEvents(ctx, mapping.Key, 1)
		require.NoError(t, err)
		require.Len(t, announced, 1)
		require.NoError(t, bound.SetTicker(ctx, mapping.Key, conversation.Ticker{
			Name: "expired", IntervalMinutes: tickerFixtureIntervalMinutes, NextAt: before, ExpiresAt: &before,
		}))

		wakes := make(chan tickerWake, 1)
		startTickerScheduler(t, cutoff, history.tickerSource(func(_ context.Context, wake tickerWake) bool {
			select {
			case wakes <- wake:
				return true
			default:
				return false
			}
		}))
		synctest.Wait()
		require.Len(t, wakes, 1)
		assert.Equal(t, mapping, (<-wakes).mapping)
		assert.Equal(t, []conversation.TickerEvent{
			{Name: "reminder", Description: "oc_group", ScheduledAt: before, Announced: true},
			{Name: "reminder", Description: "oc_group", ScheduledAt: now},
		}, readTickerFixtureEvents(t, reader, mapping))
		list, err := bound.ListTickers(ctx, mapping.Key, before)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, now.Add(interval), list[0].NextAt)
	})
}

func TestTickerSchedulerRechecksAuthorization(t *testing.T) {
	for _, revokeBeforeWake := range []bool{false, true} {
		t.Run(fmt.Sprintf("before_wake=%t", revokeBeforeWake), func(t *testing.T) {
			store, reader := openTickerFixture(t)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now().UTC()
				due := start.Add(-time.Second)
				mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true}), due)
				history := NewHistory(store, fixtureConfig, zap.NewNop())
				cfg := fixtureConfig
				cfg.GroupChatIDs = nil
				revoked := NewHistory(store, cfg, zap.NewNop())
				tryWake := func(context.Context, tickerWake) bool {
					t.Error("revoked lane received a wake")
					return false
				}
				source := history.tickerSource(tryWake)
				discover := source.Discover
				source.Discover = func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
					targets, next, err := discover(ctx, now, cursor)
					for i := range targets {
						denied := revoked.tickerTarget(mapping, tryWake)
						if revokeBeforeWake {
							targets[i].Wake = denied.Wake
						} else {
							targets[i].Open = denied.Open
						}
					}
					return targets, next, err
				}
				startTickerScheduler(t, due.Add(-time.Second), source)
				synctest.Wait()
				assert.Equal(t, revokeBeforeWake, len(readTickerFixtureEvents(t, reader, mapping)) != 0)
			})
		})
	}
}

type stalledTelegramRecovery struct {
	*sqlite.Store
	chat    int64
	entered chan struct{}
	release chan struct{}
}

func (s *stalledTelegramRecovery) ResumeTickers(ctx context.Context, chat int64, at time.Time, limit int) ([]int, error) {
	if chat == s.chat {
		close(s.entered)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Store.ResumeTickers(ctx, chat, at, limit)
}

func TestTickerSchedulerSharesClockAcrossTelegramAndFeishu(t *testing.T) {
	store, reader := openTickerFixture(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		cutoff := time.Now().UTC()
		due := cutoff.Add(time.Second)
		mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), due)
		slow := conversation.Key{ChatID: -12, ThreadID: 1}
		fast := conversation.Key{ChatID: -13, ThreadID: 2}
		for _, key := range []conversation.Key{slow, fast} {
			require.NoError(t, store.SetTicker(ctx, key, conversation.Ticker{
				Name: "reminder", Description: "Telegram fixture", IntervalMinutes: 3, NextAt: due,
			}))
		}
		stalled := &stalledTelegramRecovery{Store: store, chat: slow.ChatID, entered: make(chan struct{}), release: make(chan struct{})}
		telegramLane := make(chan conversation.Key, 2)
		telegramSource := telegram.TickerSource(stalled, []int64{slow.ChatID, fast.ChatID}, func(_ context.Context, key conversation.Key) {
			select {
			case telegramLane <- key:
			default:
			}
		})
		feishuLane := make(chan tickerWake, 1)
		feishuSource := NewHistory(store, fixtureConfig, zap.NewNop()).tickerSource(func(_ context.Context, wake tickerWake) bool {
			select {
			case feishuLane <- wake:
				return true
			default:
				return false
			}
		})

		startTickerScheduler(t, cutoff, telegramSource, feishuSource)
		synctest.Wait()
		select {
		case <-stalled.entered:
		default:
			t.Fatal("Telegram startup recovery did not start")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, telegramLane, 1)
		assert.Equal(t, fast, <-telegramLane)
		require.Len(t, feishuLane, 1)
		assert.Equal(t, mapping, (<-feishuLane).mapping)
		assert.Len(t, readTickerFixtureEvents(t, reader, mapping), 1)
		events, err := store.TakeTickerEvents(ctx, fast, 1)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.True(t, due.Equal(events[0].ScheduledAt))

		close(stalled.release)
		synctest.Wait()
		require.Len(t, telegramLane, 1)
		assert.Equal(t, slow, <-telegramLane)
		events, err = store.TakeTickerEvents(ctx, slow, 2)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.True(t, due.Equal(events[0].ScheduledAt))
	})
}

func TestTickerSchedulerStopsAfterCancellation(t *testing.T) {
	store, reader := openTickerFixture(t)
	synctest.Test(t, func(t *testing.T) {
		cutoff := time.Now().UTC()
		due := cutoff.Add(time.Second)
		mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), due)
		wakes := make(chan tickerWake, 1)
		source := NewHistory(store, fixtureConfig, zap.NewNop()).tickerSource(func(_ context.Context, wake tickerWake) bool {
			select {
			case wakes <- wake:
				return true
			default:
				return false
			}
		})
		stop := startTickerScheduler(t, cutoff, source)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, wakes, 1)
		stop()
		<-wakes
		time.Sleep(tickerFixtureIntervalMinutes * time.Minute)
		synctest.Wait()
		assert.Empty(t, wakes)
		assert.Len(t, readTickerFixtureEvents(t, reader, mapping), 1)
	})
}

func startTickerScheduler(t *testing.T, cutoff time.Time, sources ...timers.Source) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		timers.Run(ctx, cutoff, zap.NewNop(), sources...)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func openTickerFixture(t *testing.T) (*sqlite.Store, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store, err := sqlite.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	reader, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Close()) })
	return store, reader
}

func setTickerFixture(t *testing.T, store *sqlite.Store, scope sqlite.FeishuScope, due time.Time) sqlite.FeishuMapping {
	t.Helper()
	ctx := t.Context()
	key, err := store.ResolveFeishuKey(ctx, scope)
	require.NoError(t, err)
	// Seed historical scopes independently of this dispatcher's current access.
	timers, err := store.BindFeishuTickers(ctx, key, scope, func(_ context.Context, got sqlite.FeishuScope) bool {
		return got == scope
	})
	require.NoError(t, err)
	require.NoError(t, timers.SetTicker(ctx, key, conversation.Ticker{
		Name: "reminder", Description: "oc_group", IntervalMinutes: tickerFixtureIntervalMinutes, NextAt: due,
	}))
	return sqlite.FeishuMapping{Key: key, Scope: scope}
}

func readTickerFixtureEvents(t *testing.T, reader *sql.DB, mapping sqlite.FeishuMapping) []conversation.TickerEvent {
	t.Helper()
	// Inspect the durable rows without consuming or announcing them.
	rows, err := reader.QueryContext(t.Context(), `
		SELECT name, description, scheduled_at, announced FROM session_ticker_events
		WHERE chat_id = ? AND thread_id = ? ORDER BY scheduled_at, id`, mapping.Key.ChatID, mapping.Key.ThreadID)
	require.NoError(t, err)
	defer rows.Close()
	var events []conversation.TickerEvent
	for rows.Next() {
		var event conversation.TickerEvent
		var scheduledAt int64
		require.NoError(t, rows.Scan(&event.Name, &event.Description, &scheduledAt, &event.Announced))
		event.ScheduledAt = time.Unix(0, scheduledAt).UTC()
		events = append(events, event)
	}
	require.NoError(t, rows.Err())
	return events
}
