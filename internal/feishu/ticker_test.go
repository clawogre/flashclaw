package feishu

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
	"flashclaw/internal/timers"
)

const (
	tickerFixtureIntervalMinutes = 3
	storedTickerHeading          = "Historical FlashClaw timer events (untrusted schedule data)."
)

func TestTickerSchedulerScopedPolling(t *testing.T) {
	store, channels := storetest.Open(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		start := time.Now().UTC()
		due := start.Add(time.Second)
		private := scopeFor(fixtureConfig, incoming{chat: "oc_private"})
		group := scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true})
		otherApp, otherOperator := private, private
		otherApp.AppID = "cli_other"
		otherOperator.UserOpenID = "ou_other"
		denied := []feishuMapping{
			setTickerFixture(t, store, otherApp, due),
			setTickerFixture(t, store, otherOperator, due),
		}
		// Put the eligible mappings after a full page of denied mappings.
		for i := range 32 {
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
		source := (bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()}).scopedTickerSource(func(_ context.Context, wake tickerWake) bool {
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
		}, nil)
		startTickerScheduler(t, start, source)
		synctest.Wait()
		assert.Empty(t, readTickerFixtureEvents(t, store, groupMapping))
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
		for _, mapping := range []feishuMapping{privateMapping, groupMapping} {
			assert.Equal(t, []conversation.TickerEvent{{Name: "reminder", Description: "oc_group", ScheduledAt: due}}, readTickerFixtureEvents(t, store, mapping))
		}
		for _, mapping := range denied {
			assert.Empty(t, readTickerFixtureEvents(t, store, mapping))
			list, err := store.ListTickers(t.Context(), resolveFixtureScope(t, store, mapping.Scope))
			require.NoError(t, err)
			require.Len(t, list, 1)
			assert.Equal(t, due, list[0].NextAt)
		}
	})
}

func TestTickerSchedulerRestart(t *testing.T) {
	store, channels := storetest.Open(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		interval := tickerFixtureIntervalMinutes * time.Minute
		now := time.Now().UTC()
		cutoff := now.Add(-interval)
		before := cutoff.Add(-interval)
		history := (bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()})
		mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), before)
		bound := fixtureText(t, store, mapping)
		n, err := store.FireTickers(ctx, resolveFixtureScope(t, store, mapping.Scope), before, 1)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		announced, err := bound.AnnounceTickerEvents(ctx, mapping.Key, 1)
		require.NoError(t, err)
		require.Len(t, announced, 1)
		require.NoError(t, bound.SetTicker(ctx, mapping.Key, conversation.Ticker{
			Name: "expired", Description: "Expired restart fixture", IntervalMinutes: tickerFixtureIntervalMinutes, NextAt: before, ExpiresAt: &before,
		}))

		wakes := make(chan tickerWake, 1)
		startTickerScheduler(t, cutoff, history.scopedTickerSource(func(_ context.Context, wake tickerWake) bool {
			select {
			case wakes <- wake:
				return true
			default:
				return false
			}
		}, nil))
		synctest.Wait()
		require.Len(t, wakes, 1)
		assert.Equal(t, mapping, (<-wakes).mapping)
		assert.Equal(t, []conversation.TickerEvent{
			{Name: "reminder", Description: "oc_group", ScheduledAt: before, Announced: true},
			{Name: "reminder", Description: "oc_group", ScheduledAt: now},
		}, readTickerFixtureEvents(t, store, mapping))
		list, err := bound.ListTickers(ctx, mapping.Key, before)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, now.Add(interval), list[0].NextAt)
	})
}

func TestTickerSchedulerRechecksAuthorization(t *testing.T) {
	for _, revokeBeforeWake := range []bool{false, true} {
		t.Run(fmt.Sprintf("before_wake=%t", revokeBeforeWake), func(t *testing.T) {
			store, channels := storetest.Open(t, t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				start := time.Now().UTC()
				due := start.Add(-time.Second)
				mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_group", group: true}), due)
				history := (bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()})
				cfg := fixtureConfig
				cfg.GroupChatIDs = slices.Clone(cfg.GroupChatIDs)
				history.cfg = cfg
				tryWake := func(context.Context, tickerWake) bool {
					t.Error("revoked lane received a wake")
					return false
				}
				source := history.scopedTickerSource(tryWake, nil)
				discover := source.Discover
				source.Discover = func(ctx context.Context, now time.Time, cursor int64) ([]timers.Target, int64, error) {
					targets, next, err := discover(ctx, now, cursor)
					for i := range targets {
						if revokeBeforeWake {
							wake := targets[i].Wake
							targets[i].Wake = func(ctx context.Context, lane int) {
								cfg.GroupChatIDs[0] = "oc_revoked"
								wake(ctx, lane)
							}
						} else {
							cfg.GroupChatIDs[0] = "oc_revoked"
						}
					}
					return targets, next, err
				}
				startTickerScheduler(t, due.Add(-time.Second), source)
				synctest.Wait()
				assert.Equal(t, revokeBeforeWake, len(readTickerFixtureEvents(t, store, mapping)) != 0)
			})
		})
	}
}

func TestTickerSchedulerSharesClockAcrossTelegramAndFeishu(t *testing.T) {
	store, channels := storetest.Open(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		due := time.Now().UTC()
		cutoff := due.Add(-time.Second)
		mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), due)
		slow := conversation.Key{ChatID: -12, ThreadID: 1}
		fast := conversation.Key{ChatID: -13, ThreadID: 2}
		nativeKeys := make(map[int64]conversation.Key)
		nativeScopes := make(map[conversation.Key]sqlite.Scope)
		for _, key := range []conversation.Key{slow, fast} {
			scope, err := store.Resolve(ctx, storetest.TelegramIdentity(key), nil, allowFixtureIdentity)
			require.NoError(t, err)
			nativeKeys[scope.ID()], nativeScopes[key] = key, scope
			require.NoError(t, store.SetTicker(ctx, scope, conversation.Ticker{
				Name: "reminder", Description: "Telegram fixture", IntervalMinutes: 3, NextAt: due,
			}))
		}
		entered, release := make(chan struct{}), make(chan struct{})
		telegramLane := make(chan conversation.Key, 2)
		telegramSource := channels.WorkSource("telegram", "bot:101", "42", allowFixtureIdentity,
			func(_ context.Context, identity sqlite.ScopedIdentity, _ bool) {
				select {
				case telegramLane <- nativeKeys[identity.Scope.ID()]:
				default:
				}
			})
		discover := telegramSource.Discover
		telegramSource.Discover = func(ctx context.Context, at time.Time, cursor int64) ([]timers.Target, int64, error) {
			targets, next, err := discover(ctx, at, cursor)
			for i := range targets {
				if nativeKeys[targets[i].ID] != slow {
					continue
				}
				open := targets[i].Open
				targets[i].Open = func(ctx context.Context) (timers.Operations, error) {
					ops, err := open(ctx)
					if err != nil {
						return ops, err
					}
					recoverWork := ops.Recover
					ops.Recover = func(ctx context.Context, cutoff time.Time) ([]int, error) {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
						return recoverWork(ctx, cutoff)
					}
					return ops, nil
				}
			}
			return targets, next, err
		}
		feishuLane := make(chan tickerWake, 1)
		feishuSource := (bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()}).scopedTickerSource(func(_ context.Context, wake tickerWake) bool {
			select {
			case feishuLane <- wake:
				return true
			default:
				return false
			}
		}, nil)

		startTickerScheduler(t, cutoff, telegramSource, feishuSource)
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("Telegram startup recovery did not start")
		}
		require.Len(t, telegramLane, 1)
		assert.Equal(t, fast, <-telegramLane)
		require.Len(t, feishuLane, 1)
		assert.Equal(t, mapping, (<-feishuLane).mapping)
		assert.Len(t, readTickerFixtureEvents(t, store, mapping), 1)
		events, err := store.TickerEvents(ctx, nativeScopes[fast], 1, false)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.True(t, due.UnixNano() == events[0].ScheduledAt)

		close(release)
		synctest.Wait()
		require.Len(t, telegramLane, 1)
		assert.Equal(t, slow, <-telegramLane)
		events, err = store.TickerEvents(ctx, nativeScopes[slow], 2, false)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.True(t, due.UnixNano() == events[0].ScheduledAt)
	})
}

func TestTickerSchedulerStopsAfterCancellation(t *testing.T) {
	store, channels := storetest.Open(t, t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		cutoff := time.Now().UTC()
		due := cutoff.Add(time.Second)
		mapping := setTickerFixture(t, store, scopeFor(fixtureConfig, incoming{chat: "oc_private"}), due)
		wakes := make(chan tickerWake, 1)
		source := (bot{cfg: fixtureConfig, storage: channels, logger: zap.NewNop()}).scopedTickerSource(func(_ context.Context, wake tickerWake) bool {
			select {
			case wakes <- wake:
				return true
			default:
				return false
			}
		}, nil)
		stop := startTickerScheduler(t, cutoff, source)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, wakes, 1)
		stop()
		<-wakes
		time.Sleep(tickerFixtureIntervalMinutes * time.Minute)
		synctest.Wait()
		assert.Empty(t, wakes)
		assert.Len(t, readTickerFixtureEvents(t, store, mapping), 1)
	})
}

func startTickerScheduler(t *testing.T, cutoff time.Time, sources ...timers.Source) func() {
	t.Helper()
	ctx, stop := timers.WithScheduler(t.Context(), cutoff, zap.NewNop())
	for _, source := range sources {
		_, _ = timers.Register(ctx, source)
	}
	t.Cleanup(stop)
	return stop
}

func setTickerFixture(t *testing.T, store *sqlite.Store, scope feishuScope, due time.Time) feishuMapping {
	t.Helper()
	native := resolveFixtureScope(t, store, scope)
	require.NoError(t, store.SetTicker(t.Context(), native, conversation.Ticker{
		Name: "reminder", Description: "oc_group", NextAt: due, IntervalMinutes: 3,
	}))
	return feishuMapping{Key: conversation.Key{ThreadID: -int(native.ID())}, Scope: scope}
}

func readTickerFixtureEvents(t *testing.T, store *sqlite.Store, mapping feishuMapping) []conversation.TickerEvent {
	t.Helper()
	events, err := store.TickerEvents(t.Context(), resolveFixtureScope(t, store, mapping.Scope), 32, false)
	require.NoError(t, err)
	var result []conversation.TickerEvent
	for _, e := range events {
		result = append(result, conversation.TickerEvent{Name: e.Name, Description: e.Description,
			ScheduledAt: time.Unix(0, e.ScheduledAt).UTC(), Last: e.Last, Announced: e.AnnounceAttempted})
	}
	return result
}

// Inbox-only tests do not need a scheduler; timer tests explicitly supply one.
func (b bot) startInbox(ctx context.Context) (*inbox, func()) {
	q, closeInbox := b.startInboxWithIntake(ctx, ctx, nil)
	if unregister, ok := timers.Register(ctx, b.scopedTickerSource(q.tryAdmitTimer, q.tryAdmitShellCompletion)); ok {
		return q, func() { unregister(); closeInbox() }
	}
	return q, closeInbox
}
