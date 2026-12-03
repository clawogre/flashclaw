// Package diskfifo wraps an existing disk FIFO with a priority retry FIFO.
package diskfifo

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nsqio/go-diskqueue"
)

var ErrClosed = errors.New("disk FIFO is closed")

var ErrDrained = errors.New("disk FIFO is drained")

type Config struct {
	MaxBytesPerFile, SyncEvery int64
	MinMessage, MaxMessage     int32
	SyncTimeout                time.Duration
}

// Queue has a single consumer. A Take is destructive; a caller that wants to
// retry explicitly puts the original message back. Retry state is not stored.
type Queue struct {
	regular, priority diskqueue.Interface
	mu                sync.Mutex // Orders PutBack against the choice of queue in Take.
	ready             chan struct{}
	closed            chan struct{}
	closeOnce         sync.Once
	closeErr          error
}

// Open requires an existing directory owned exclusively by this queue.
// The regular FIFO keeps its original diskqueue name and file format.
func Open(dir, name string, cfg Config, logf diskqueue.AppLogFunc) *Queue {
	open := func(name string) diskqueue.Interface {
		return diskqueue.New(name, dir, cfg.MaxBytesPerFile, cfg.MinMessage, cfg.MaxMessage, cfg.SyncEvery, cfg.SyncTimeout, logf)
	}
	return &Queue{regular: open(name), priority: open(name + "-retry"), ready: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (q *Queue) Put(b []byte) error { return q.put(q.regular, b) }

func (q *Queue) PutBack(b []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.put(q.priority, b)
}

func (q *Queue) put(target diskqueue.Interface, b []byte) error {
	select {
	case <-q.closed:
		return ErrClosed
	default:
	}
	if err := target.Put(b); err != nil {
		return err
	}
	select {
	case q.ready <- struct{}{}:
	default:
	}
	return nil
}

func (q *Queue) Depth() int64 { return q.priority.Depth() + q.regular.Depth() }

// Take reads the retry FIFO first. Only an empty retry FIFO permits reading
// the regular FIFO. The caller cannot tell which FIFO held the message.
func (q *Queue) Take(ctx context.Context) ([]byte, error) {
	return q.TakeUntil(ctx, nil)
}

// TakeUntil drains queued rows before returning ErrDrained when ingressDone closes.
func (q *Queue) TakeUntil(ctx context.Context, ingressDone <-chan struct{}) ([]byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		select {
		case <-q.closed:
			return nil, ErrClosed
		default:
		}
		b, pending := q.tryTake(ctx)
		if b != nil {
			return b, nil
		}
		if pending {
			continue
		}
		select {
		case <-ingressDone:
			// A final Put can race the empty check above.
			if q.Depth() == 0 {
				return nil, ErrDrained
			}
		case <-q.ready:
		case <-q.closed:
		case <-ctx.Done():
		}
	}
}

func (q *Queue) tryTake(ctx context.Context) ([]byte, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, fifo := range []diskqueue.Interface{q.priority, q.regular} {
		if fifo.Depth() == 0 {
			continue
		}
		// If a disk read fails, diskqueue can discard the damaged segment
		// after the depth check. Recheck rather than waiting indefinitely.
		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()
		select {
		case data := <-fifo.ReadChan():
			return data, true
		case <-ctx.Done():
		case <-q.closed:
		case <-timer.C:
		}
		return nil, true
	}
	return nil, false
}

func (q *Queue) Close() error {
	q.closeOnce.Do(func() {
		close(q.closed)
		q.closeErr = errors.Join(q.priority.Close(), q.regular.Close())
	})
	return q.closeErr
}
