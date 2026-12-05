// Package timers schedules persisted conversation timers and wakes their owning lanes.
package timers

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	BatchSize    = 64
	storeTimeout = 12 * time.Second
)

// Operations are the persisted operations for one destination. Recovery and
// Pending return opaque lane IDs local to that destination.
type Operations struct {
	Recover func(context.Context, time.Time) ([]int, error)
	Fire    func(context.Context, time.Time, int) (int, error)
	Pending func(context.Context) ([]int, error)
}

// Target is one independently scheduled storage partition. ID is unique
// within its Source. Wake offers a notification to the owning lane, which
// claims the persisted events. Wake must not wait for lane capacity.
type Target struct {
	ID   int64
	Open func(context.Context) (Operations, error)
	Wake func(context.Context, int)
}

// Source selects allowed destinations. Initial destinations recover even when
// idle. Discover selects due or pending destinations and may return a cursor
// to continue discovery on the next tick.
type Source struct {
	Initial  []Target
	Discover func(context.Context, time.Time, int64) ([]Target, int64, error)
}

// Run owns one clock and restart cutoff for all sources. A source can miss a
// clock signal while discovering work, and each destination can have one
// outstanding pass and one coalesced follow-up. Run joins all work on exit.
func Run(ctx context.Context, cutoff time.Time, logger *zap.Logger, sources ...Source) {
	clock := time.NewTicker(time.Second)
	defer clock.Stop()
	var workers sync.WaitGroup
	signals := make([]chan struct{}, len(sources))
	for i, source := range sources {
		signal := make(chan struct{}, 1)
		signals[i] = signal
		workers.Go(func() { runSource(ctx, cutoff, logger, source, signal) })
	}
	defer workers.Wait()
	for ctx.Err() == nil {
		for _, signal := range signals {
			select {
			case signal <- struct{}{}:
			default:
			}
		}
		select {
		case <-ctx.Done():
		case <-clock.C:
		}
	}
}

type pass struct {
	target Target
	active bool
}

type destination struct {
	recovered bool
	running   bool
	next      *pass
}

// A source owns its cursor and destination state. Only the destination's
// worker performs persisted operations or offers lane wakes.
func runSource(ctx context.Context, cutoff time.Time, logger *zap.Logger, source Source, signal <-chan struct{}) {
	var workers sync.WaitGroup
	defer workers.Wait()
	var mu sync.Mutex
	states := make(map[int64]*destination)
	submit := func(work pass) {
		mu.Lock()
		defer mu.Unlock()
		state := states[work.target.ID]
		if state == nil {
			state = &destination{recovered: cutoff.IsZero()}
			states[work.target.ID] = state
		}
		if !work.active && (state.recovered || state.running) {
			return
		}
		if state.running {
			state.next = &work
			return
		}
		state.running = true
		recovered := state.recovered
		workers.Go(func() {
			for {
				if ctx.Err() == nil {
					recovered = runPass(ctx, cutoff, logger, work, recovered)
				}
				mu.Lock()
				state.recovered = recovered
				if state.next == nil || ctx.Err() != nil {
					state.running = false
					state.next = nil
					mu.Unlock()
					return
				}
				work = *state.next
				state.next = nil
				mu.Unlock()
			}
		})
	}

	var cursor int64
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-signal:
		}
		// Start recovery independently of discovery and the other partitions.
		for _, target := range source.Initial {
			submit(pass{target: target})
		}
		discovery, cancel := context.WithTimeout(ctx, storeTimeout)
		active, next, err := source.Discover(discovery, time.Now(), cursor)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				logger.Warn("discover active timer destinations failed", zap.Error(err))
			}
			continue
		}
		cursor = next
		for _, target := range active {
			submit(pass{target: target, active: true})
		}
	}
}

func runPass(ctx context.Context, cutoff time.Time, logger *zap.Logger, work pass, recovered bool) bool {
	storeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	ops, err := work.target.Open(storeCtx)
	if err == nil && !recovered {
		if work.active {
			// Poll will read pending events after firing, including recovered ones.
			_, err = ops.Recover(storeCtx, cutoff)
		} else {
			err = Recover(storeCtx, ops, cutoff, work.target.Wake)
		}
		recovered = err == nil
	}
	if err == nil && work.active && storeCtx.Err() == nil {
		err = Poll(storeCtx, ops, time.Now(), work.target.Wake)
	}
	if err != nil && ctx.Err() == nil {
		logger.Warn("session timer poll failed", zap.Error(err))
	}
	return recovered
}

func wakePending(ctx context.Context, lanes []int, wake func(context.Context, int)) {
	for _, lane := range lanes {
		if ctx.Err() != nil {
			return
		}
		wake(ctx, lane)
	}
}

// Recover applies the fixed restart cutoff and wakes previously persisted work.
func Recover(ctx context.Context, ops Operations, cutoff time.Time, wake func(context.Context, int)) error {
	lanes, err := ops.Recover(ctx, cutoff)
	if err == nil {
		wakePending(ctx, lanes, wake)
	}
	return err
}

// Poll fires a bounded batch and retries every listed pending wake, including
// when firing fails. A wake does not consume persisted work.
func Poll(ctx context.Context, ops Operations, at time.Time, wake func(context.Context, int)) error {
	_, fireErr := ops.Fire(ctx, at, BatchSize)
	lanes, err := ops.Pending(ctx)
	if err == nil {
		wakePending(ctx, lanes, wake)
	}
	return errors.Join(fireErr, err)
}
