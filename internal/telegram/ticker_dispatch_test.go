package telegram

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/single"
	"flashclaw/internal/storage/sqlite/single/storetest"
	"flashclaw/internal/timers"
)

type tickerDispatchProbe struct {
	source            timers.Source
	discovered, fired atomic.Int64
	failFirst         bool
	blockedID         int64
	entered, release  chan struct{}
}

func (p *tickerDispatchProbe) discover(ctx context.Context, at time.Time, cursor int64) ([]timers.Target, int64, error) {
	if p.discovered.Add(1) == 1 && p.failFirst {
		return nil, cursor, errors.New("temporary timer discovery failure")
	}
	targets, next, err := p.source.Discover(ctx, at, cursor)
	for i, target := range targets {
		targets[i].Open = func(ctx context.Context) (timers.Operations, error) {
			ops, err := target.Open(ctx)
			if err != nil {
				return ops, err
			}
			fire := ops.Fire
			ops.Fire = func(ctx context.Context, at time.Time, limit int) (int, error) {
				p.fired.Add(1)
				if target.ID == p.blockedID {
					select {
					case p.entered <- struct{}{}:
					default:
					}
					select {
					case <-p.release:
					case <-ctx.Done():
						return 0, ctx.Err()
					}
				}
				return fire(ctx, at, limit)
			}
			return ops, nil
		}
	}
	return targets, next, err
}

func startTickerDispatchFixture(t *testing.T, cutoff time.Time, source timers.Source) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	workers.Go(func() { timers.Run(ctx, cutoff, zap.NewNop(), source) })
	t.Cleanup(func() { cancel(); workers.Wait() })
}

func TestIdleTickerDispatchSharesOneRead(t *testing.T) {
	for _, n := range []int{1, 8, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				database, channels := storetest.Open(t, t.TempDir())
				allowed := make(map[int64]bool, n)
				for i := range n {
					key := conversation.Key{ChatID: -int64(i + 1)}
					allowed[key.ChatID] = true
					bindTestLane(t, database, channels, key)
				}
				probe := &tickerDispatchProbe{source: scopedTickerSource(channels, contextTestBotID, 42, allowed, func(conversation.Key, bool) {
					t.Error("idle SQLite woke a topic")
				})}
				startTickerDispatchFixture(t, time.Time{}, timers.Source{Discover: probe.discover})
				time.Sleep(9500 * time.Millisecond)
				synctest.Wait()
				require.EqualValues(t, 10, probe.discovered.Load())
				require.Zero(t, probe.fired.Load())
			})
		})
	}
}

func TestTickerDispatchRetriesAndDoesNotWaitForAnotherChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, now := t.Context(), time.Now()
		database, channels := storetest.Open(t, t.TempDir())
		slow := conversation.Key{ChatID: -1}
		due := conversation.Key{ChatID: -2, ThreadID: 2}
		pending := conversation.Key{ChatID: -(1<<53 + 1), ThreadID: 3}
		later := conversation.Key{ChatID: -4, ThreadID: 4}
		denied := conversation.Key{ChatID: -5, ThreadID: 5}
		cmd := conversation.TickerCommand{Action: "set", Name: "batch", Interval: "5m", ExpiresIn: "1h", Description: tickerTestDescription}
		lanes := make(map[conversation.Key]testLane)
		allowed := make(map[int64]bool)
		for _, key := range []conversation.Key{slow, due, pending, later, denied} {
			lane := bindTestLane(t, database, channels, key)
			lanes[key] = lane
			if key != denied {
				allowed[key.ChatID] = true
			}
			start := now.Add(-5 * time.Minute)
			if key == later {
				start = now
			}
			_, err := cmd.Execute(ctx, lane.History, key, start)
			require.NoError(t, err)
		}
		pendingLane := lanes[pending]
		pendingLane.fire(t, ctx, now, 1, 1)
		announced, err := pendingLane.History.AnnounceTickerEvents(ctx, pending, 1)
		require.NoError(t, err)
		require.Len(t, announced, 1)
		removed, err := pendingLane.History.RemoveTicker(ctx, pending, cmd.Name)
		require.NoError(t, err)
		require.True(t, removed)

		seen := make(chan conversation.Key, 16)
		source := scopedTickerSource(channels, contextTestBotID, 42, allowed, func(key conversation.Key, shell bool) {
			if shell {
				t.Error("unexpected shell wake")
			}
			seen <- key
		})
		preDeadline, _, err := source.Discover(ctx, now.Add(-time.Nanosecond), 0)
		require.NoError(t, err)
		require.Len(t, preDeadline, 1)
		require.Equal(t, pendingLane.scope.ID(), preDeadline[0].ID)

		probe := &tickerDispatchProbe{source: source, failFirst: true, blockedID: lanes[slow].scope.ID(), entered: make(chan struct{}, 1), release: make(chan struct{})}
		startTickerDispatchFixture(t, time.Time{}, timers.Source{Discover: probe.discover})
		synctest.Wait()
		require.EqualValues(t, 1, probe.discovered.Load())
		require.Zero(t, probe.fired.Load())
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, probe.entered, 1)
		require.Len(t, seen, 2)
		require.ElementsMatch(t, []conversation.Key{due, pending}, []conversation.Key{<-seen, <-seen})
		for _, key := range []conversation.Key{due, pending} {
			lane := lanes[key]
			id, events, err := database.ClaimTickerEvents(ctx, lane.scope, single.EventTarget{Now: now}, 8)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, now.UnixNano(), events[0].ScheduledAt)
			require.Equal(t, key == pending, events[0].AnnounceAttempted)
			require.NoError(t, lane.History.FinishSilentTurn(ctx, key, id))
		}
		close(probe.release)
		synctest.Wait()
		require.Len(t, seen, 1)
		require.Equal(t, slow, <-seen)
	})
}

func BenchmarkIdleTickerScheduling(b *testing.B) {
	for _, n := range []int{1, 8, 32} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			database, channels := storetest.Open(b, b.TempDir())
			allowed := make(map[int64]bool, n)
			for i := range n {
				key := conversation.Key{ChatID: -int64(i + 1)}
				allowed[key.ChatID] = true
				bindTestLane(b, database, channels, key)
			}
			source := scopedTickerSource(channels, contextTestBotID, 42, allowed, func(conversation.Key, bool) {
				b.Error("idle scope woke a topic")
			})
			ctx, now := b.Context(), time.Now()
			b.ReportAllocs()
			for b.Loop() {
				targets, _, err := source.Discover(ctx, now, 0)
				if err != nil || len(targets) != 0 {
					b.Fatalf("idle discovery = %v, %v", targets, err)
				}
			}
		})
	}
}

// The boot delivery test exercises RunScoped. This fault is injected at the
// scheduler operation boundary so the durable scoped recovery still runs.
func TestScopedTickerSchedulerRetriesStartupRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		database, channels := storetest.Open(t, t.TempDir())
		key := conversation.Key{ChatID: -40, ThreadID: 42}
		lane := bindTestLane(t, database, channels, key)
		now := time.Now()
		require.NoError(t, lane.History.SetTicker(t.Context(), key, conversation.Ticker{
			Name: "fixture", Description: "synthetic startup timer", IntervalMinutes: 5, NextAt: now, ExpiresAt: &now,
		}))
		lane.fire(t, t.Context(), now, 1, 1)
		seen := make(chan conversation.Key, 2)
		source := scopedTickerSource(channels, contextTestBotID, 42, map[int64]bool{key.ChatID: true}, func(key conversation.Key, _ bool) { seen <- key })
		var attempts atomic.Int32
		discover := source.Discover
		source.Discover = func(ctx context.Context, at time.Time, cursor int64) ([]timers.Target, int64, error) {
			targets, next, err := discover(ctx, at, cursor)
			for i, target := range targets {
				targets[i].Open = func(ctx context.Context) (timers.Operations, error) {
					ops, err := target.Open(ctx)
					if err != nil {
						return ops, err
					}
					recover := ops.Recover
					ops.Recover = func(ctx context.Context, at time.Time) ([]int, error) {
						if attempts.Add(1) == 1 {
							return nil, errors.New("temporary scoped recovery failure")
						}
						return recover(ctx, at)
					}
					return ops, nil
				}
			}
			return targets, next, err
		}
		startTickerDispatchFixture(t, now, source)
		synctest.Wait()
		require.EqualValues(t, 1, attempts.Load())
		require.Empty(t, seen)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 2, attempts.Load())
		require.Len(t, seen, 1)
		require.Equal(t, key, <-seen)
	})
}
