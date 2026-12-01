package telegram

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type tickerDispatchProbe struct {
	conversation.TickerStore
	active, fired, pending atomic.Int64
	failFirst              bool
	blockedChat            int64
	entered, release       chan struct{}
}

func (p *tickerDispatchProbe) ActiveTickerChats(ctx context.Context, allowed []int64, at time.Time) ([]int64, error) {
	if p.active.Add(1) == 1 && p.failFirst {
		return nil, errors.New("temporary cannot discover active timer chats")
	}
	return p.TickerStore.ActiveTickerChats(ctx, allowed, at)
}

func (p *tickerDispatchProbe) FireTickers(ctx context.Context, chat int64, at time.Time, limit int) (int, error) {
	p.fired.Add(1)
	if chat == p.blockedChat {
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
	return p.TickerStore.FireTickers(ctx, chat, at, limit)
}

func (p *tickerDispatchProbe) PendingTickerTopics(ctx context.Context, chat int64, limit int) ([]int, error) {
	p.pending.Add(1)
	return p.TickerStore.PendingTickerTopics(ctx, chat, limit)
}

func startTickerDispatchFixture(t *testing.T, store conversation.TickerStore, chats []int64, lookup func(conversation.Key) *topicTickers) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var workers sync.WaitGroup
	wakes := make(map[int64]chan struct{}, len(chats))
	for _, chat := range chats {
		wake := make(chan struct{}, 1)
		wakes[chat] = wake
		workers.Go(func() {
			runTickerChat(ctx, store, chat, time.Time{}, func(thread int) *topicTickers {
				return lookup(conversation.Key{ChatID: chat, ThreadID: thread})
			}, wake, zap.NewNop())
		})
	}
	workers.Go(func() { runTickerDispatch(ctx, store, chats, wakes, zap.NewNop()) })
	t.Cleanup(func() { cancel(); workers.Wait() })
}

func TestIdleTickerDispatchSharesOneRead(t *testing.T) {
	for _, n := range []int{1, 8, 32} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			store := openContextTestStore(t)
			synctest.Test(t, func(t *testing.T) {
				chats := make([]int64, n)
				for i := range chats {
					chats[i] = -int64(i + 1)
				}
				p := &tickerDispatchProbe{TickerStore: store}
				startTickerDispatchFixture(t, p, chats, func(conversation.Key) *topicTickers {
					t.Error("empty SQLite woke a topic")
					return nil
				})
				time.Sleep(9500 * time.Millisecond)
				synctest.Wait()
				if a, f, q := p.active.Load(), p.fired.Load(), p.pending.Load(); a != 10 || f != 0 || q != 0 {
					t.Fatalf("idle queries: active=%d fire=%d pending=%d, want 10/0/0", a, f, q)
				}
			})
		})
	}
}

func TestTickerDispatchRetriesAndDoesNotWaitForAnotherChat(t *testing.T) {
	store := openContextTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, now := t.Context(), time.Now()
		slow := conversation.Key{ChatID: -1, ThreadID: 1}
		due := conversation.Key{ChatID: -2, ThreadID: 2}
		pending := conversation.Key{ChatID: -(1<<53 + 1), ThreadID: 3}
		later := conversation.Key{ChatID: -4, ThreadID: 4}
		denied := conversation.Key{ChatID: -5, ThreadID: 5}
		cmd := conversation.TickerCommand{Action: "set", Name: "batch", Interval: "5m", ExpiresIn: "1h", Description: tickerTestDescription}
		for _, key := range []conversation.Key{slow, due, pending, later, denied} {
			start := now.Add(-5 * time.Minute)
			if key == later {
				start = now
			}
			if _, err := cmd.Execute(ctx, store, key, start); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := store.FireTickers(ctx, pending.ChatID, now, 1); err != nil || n != 1 {
			t.Fatalf("seed pending only: %d, %v", n, err)
		}
		if events, err := store.AnnounceTickerEvents(ctx, pending, 1); err != nil || len(events) != 1 {
			t.Fatalf("seed announced event: %v, %v", events, err)
		}
		if ok, err := store.RemoveTicker(ctx, pending, cmd.Name); err != nil || !ok {
			t.Fatalf("remove pending-only schedule: %t, %v", ok, err)
		}
		chats := []int64{slow.ChatID, due.ChatID, pending.ChatID, later.ChatID}
		if got, err := store.ActiveTickerChats(ctx, chats, now.Add(-time.Nanosecond)); err != nil || !slices.Equal(got, []int64{pending.ChatID}) {
			t.Fatalf("pre-deadline selection = %v, %v", got, err)
		}
		p := &tickerDispatchProbe{TickerStore: store, failFirst: true, blockedChat: slow.ChatID, entered: make(chan struct{}, 1), release: make(chan struct{})}
		seen := make(chan conversation.Key, len(chats))
		startTickerDispatchFixture(t, p, chats, func(key conversation.Key) *topicTickers {
			seen <- key
			return nil
		})
		synctest.Wait()
		if p.active.Load() != 1 || p.fired.Load() != 0 {
			t.Fatal("discovery failure should wait for the next round")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(p.entered) != 1 || len(seen) != 2 {
			t.Fatalf("another chat waited on a blocked fire call: blocked=%d observed=%d", len(p.entered), len(seen))
		}
		for range 2 {
			key := <-seen
			if key != due && key != pending {
				t.Fatalf("unexpectedly dispatched %+v", key)
			}
			events, err := store.TakeTickerEvents(ctx, key, 8)
			if err != nil || len(events) != 1 || !events[0].ScheduledAt.Equal(now) || events[0].Announced != (key == pending) {
				t.Fatalf("wrong pending events for %+v: %v, %v", key, events, err)
			}
		}
		close(p.release)
		synctest.Wait()
		if len(seen) != 1 || <-seen != slow {
			t.Fatal("released chat's event was not dispatched")
		}
	})
}

func BenchmarkIdleTickerScheduling(b *testing.B) {
	store := openContextTestStore(b)
	for _, n := range []int{1, 8, 32} {
		ids := make([]int64, n)
		for i := range ids {
			ids[i] = -int64(i + 1)
		}
		for _, batched := range []bool{false, true} {
			b.Run(fmt.Sprintf("chats=%d/batched=%t", n, batched), func(b *testing.B) {
				ctx, now := b.Context(), time.Now()
				b.ReportAllocs()
				for b.Loop() {
					if batched {
						if _, err := store.ActiveTickerChats(ctx, ids, now); err != nil {
							b.Fatal(err)
						}
					} else {
						for _, id := range ids {
							if err := pollTickers(ctx, store, id, now, nil); err != nil {
								b.Fatal(err)
							}
						}
					}
				}
			})
		}
	}
}
