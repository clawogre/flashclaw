// Package timers schedules persisted conversation timers and wakes their owning lanes.
package timers

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

const (
	BatchSize    = 64
	storeTimeout = 12 * time.Second
)

// Operations are the persisted operations for one destination. Recovery and
// Pending return opaque lane IDs local to that destination. Recover and Fire
// are optional for sources that only wake already-persisted work.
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
	Name     string
	Initial  []Target
	Discover func(context.Context, time.Time, int64) ([]Target, int64, error)
}

type schedulerKey struct{}

type scheduler struct {
	ctx     context.Context
	cutoff  time.Time
	logger  *zap.Logger
	mu      sync.Mutex
	signals map[chan struct{}]struct{}
	workers sync.WaitGroup
}

// WithScheduler starts the clock for a service. Stop joins all registered
// sources and must be called before closing their storage.
func WithScheduler(ctx context.Context, cutoff time.Time, logger *zap.Logger) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	s := &scheduler{ctx: ctx, cutoff: cutoff, logger: logger, signals: make(map[chan struct{}]struct{})}
	clock := time.NewTicker(time.Second)
	s.workers.Go(func() {
		defer clock.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-clock.C:
				s.mu.Lock()
				for signal := range s.signals {
					select {
					case signal <- struct{}{}:
					default:
					}
				}
				s.mu.Unlock()
			}
		}
	})
	return context.WithValue(ctx, schedulerKey{}, s), func() {
		s.mu.Lock()
		cancel()
		s.mu.Unlock()
		s.workers.Wait()
	}
}

// Register adds a source when its lane admission is ready. The returned
// function cancels and joins this source without affecting other platforms.
func Register(ctx context.Context, source Source) (unregister func(), ok bool) {
	s, _ := ctx.Value(schedulerKey{}).(*scheduler)
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || ctx.Err() != nil {
		return func() {}, true
	}
	sourceCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	done := make(chan struct{})
	signal := make(chan struct{}, 1)
	s.signals[signal] = struct{}{}
	signal <- struct{}{}
	s.workers.Go(func() {
		defer close(done)
		runSource(sourceCtx, s.cutoff, s.logger, source, signal)
	})
	return func() {
		s.mu.Lock()
		delete(s.signals, signal)
		s.mu.Unlock()
		cancel()
		stop()
		<-done
	}, true
}

// Run schedules a fixed set of sources and joins them when ctx is canceled.
func Run(ctx context.Context, cutoff time.Time, logger *zap.Logger, sources ...Source) {
	ctx, stop := WithScheduler(ctx, cutoff, logger)
	defer stop()
	for _, source := range sources {
		unregister, _ := Register(ctx, source)
		defer unregister()
	}
	<-ctx.Done()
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
					recovered = runPass(ctx, cutoff, logger, source.Name, work, recovered)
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

func runPass(ctx context.Context, cutoff time.Time, logger *zap.Logger, source string, work pass, recovered bool) bool {
	storeCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	fields := []zap.Field{zap.Int64("target_id", work.target.ID), zap.String("work_source", source)}
	ops, err := work.target.Open(storeCtx)
	if err == nil && !recovered {
		if work.active && ops.Recover != nil {
			// Poll will read pending events after firing, including recovered ones.
			_, err = ops.Recover(storeCtx, cutoff)
		} else {
			err = Recover(storeCtx, ops, cutoff, work.target.Wake)
		}
		recovered = err == nil
	}
	if err == nil && work.active && storeCtx.Err() == nil {
		err = poll(storeCtx, ops, time.Now(), work.target.Wake, fields...)
	}
	if err != nil && ctx.Err() == nil {
		logger.Warn("session timer poll failed", append(fields, zap.Error(err))...)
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
	if ops.Recover == nil {
		return nil
	}
	lanes, err := ops.Recover(ctx, cutoff)
	if err == nil {
		wakePending(ctx, lanes, wake)
	}
	return err
}

// Poll fires a bounded batch and retries every listed pending wake, including
// when firing fails. A wake does not consume persisted work.
func Poll(ctx context.Context, ops Operations, at time.Time, wake func(context.Context, int)) error {
	return poll(ctx, ops, at, wake)
}

func poll(ctx context.Context, ops Operations, at time.Time, wake func(context.Context, int), scope ...zap.Field) error {
	var fired int
	var fireErr error
	if ops.Fire != nil {
		fired, fireErr = ops.Fire(ctx, at, BatchSize)
	}
	lanes, err := ops.Pending(ctx)
	if fireErr != nil || err != nil || fired != 0 || len(lanes) != 0 {
		servicelog.Debug(ctx, "scheduled work poll evaluated", append(scope, zap.Time("scanned_at", at), zap.Int("fired", fired),
			zap.Ints("pending_lanes", lanes), zap.NamedError("fire_error", fireErr), zap.NamedError("pending_error", err))...)
	}
	if err == nil {
		wakePending(ctx, lanes, wake)
	}
	return errors.Join(fireErr, err)
}
