package conversation

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ShutdownInterruption identifies a turn interrupted by the service stopping.
type ShutdownInterruption struct{}

func (*ShutdownInterruption) Error() string { return "service is shutting down" }

var ErrShutdown = &ShutdownInterruption{}

type shutdownGraceKey struct{}

// WithShutdownGrace pairs the service stop cause with its grace lifetime.
func WithShutdownGrace(ctx, grace context.Context) context.Context {
	return context.WithValue(ctx, shutdownGraceKey{}, grace)
}

type shutdownSourceKey struct{}

func IsShutdown(ctx context.Context) bool {
	if source, _ := ctx.Value(shutdownSourceKey{}).(context.Context); source != nil && ctx.Err() != nil {
		return IsShutdown(source)
	}
	return errors.Is(context.Cause(ctx), ErrShutdown)
}

// InheritShutdown preserves shutdown semantics on a turn root that strips
// the platform's context values.
func InheritShutdown(ctx, source context.Context) context.Context {
	ctx = context.WithValue(ctx, shutdownSourceKey{}, source)
	if source.Value(shutdownGraceKey{}) != nil {
		ctx = WithShutdownGrace(ctx, ShutdownGrace(source))
	}
	return ctx
}

type shutdownGraceContext struct {
	context.Context
	values context.Context
}

func (c shutdownGraceContext) Value(key any) any { return c.values.Value(key) }

// ShutdownGrace is for service-owned output such as shutdown progress.
// Model and turn work must use DispatchModelRequest or the original context.
func ShutdownGrace(ctx context.Context) context.Context {
	if grace, _ := ctx.Value(shutdownGraceKey{}).(context.Context); grace != nil {
		return shutdownGraceContext{Context: grace, values: context.WithoutCancel(ctx)}
	}
	return ctx
}

// keepDispatchedWork preserves the caller deadline and cancellations that did
// not originate with the service stop. It must be released by the caller.
func keepDispatchedWork(ctx context.Context) (context.Context, func()) {
	if ctx.Value(shutdownGraceKey{}) == nil {
		return ctx, func() {}
	}
	base := ShutdownGrace(ctx)
	cancelDeadline := func() {}
	if deadline, ok := ctx.Deadline(); ok {
		base, cancelDeadline = context.WithDeadline(base, deadline)
	}
	work, cancel := context.WithCancelCause(base)
	propagate := func() {
		if !IsShutdown(ctx) {
			cancel(context.Cause(ctx))
		}
	}
	stop := context.AfterFunc(ctx, propagate)
	if ctx.Err() != nil {
		propagate()
	}
	return work, func() {
		stop()
		cancel(nil)
		cancelDeadline()
	}
}

// DispatchModelRequest checks admission at transport handoff. Only work that
// crosses this boundary can remain live after the service stops. A deferred
// timer turn commits its dispatch intent using the original work lifetime.
func DispatchModelRequest(ctx context.Context) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, WorkInterruption(ctx, err)
	}
	work, release := keepDispatchedWork(ctx)
	if err := commitPreparedTickerRequest(ctx); err != nil {
		release()
		return nil, nil, WorkInterruption(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, nil, WorkInterruption(ctx, err)
	}
	if err := acknowledgeInputTransport(ctx); err != nil {
		release()
		return nil, nil, WorkInterruption(ctx, err)
	}
	return work, release, nil
}

// WorkInterruption normalizes errors from shutdown, including transport
// errors and failed writes after the shared grace period expires.
func WorkInterruption(ctx context.Context, err error) error {
	if err != nil && IsShutdown(ctx) {
		return ErrShutdown
	}
	return err
}

type validatedFinalKey struct{}

// MarkValidatedFinal is called by providers only for a complete final response
// from a dispatched request. A terminal tool result cannot grant this permit.
func MarkValidatedFinal(ctx context.Context) {
	if accepted, _ := ctx.Value(validatedFinalKey{}).(*bool); accepted != nil {
		*accepted = true
	}
}

type savedFinalKey struct{}

// WithSavedFinalObserver reports that a provider-validated final reply has
// reached history. Presentation can then finish under the shutdown budget.
func WithSavedFinalObserver(ctx context.Context, saved func()) context.Context {
	return context.WithValue(ctx, savedFinalKey{}, saved)
}

const shutdownTimeout = time.Minute

// ErrTransportStopped cancels peer work after an unexpected transport exit.
var ErrTransportStopped = errors.New("channel transport stopped")

type serviceShutdownKey struct{}

type serviceLifetimes struct {
	work, output context.Context
	observeStop  func()
}

// ShareServiceShutdown gives both transports the same shutdown budget.
func ShareServiceShutdown(parent context.Context) (context.Context, func()) {
	work, output, observeStop, closeService := ServiceShutdown(parent)
	return context.WithValue(parent, serviceShutdownKey{}, serviceLifetimes{work, output, observeStop}), closeService
}

// ServiceShutdown owns one grace period for all conversation workers. Ordinary startup cleanup
// cancels both lifetimes immediately.
func ServiceShutdown(parent context.Context) (work, output context.Context, observeStop, closeService func()) {
	if shared, ok := parent.Value(serviceShutdownKey{}).(serviceLifetimes); ok {
		projected := shutdownGraceContext{Context: shared.work, values: parent}
		local, cancel := context.WithCancelCause(projected)
		observeStop = func() {
			shared.observeStop()
			if shared.work.Err() != nil {
				cancel(context.Cause(shared.work))
			}
		}
		return InheritShutdown(local, shared.work), shared.output, observeStop, func() { cancel(nil) }
	}
	base := context.WithoutCancel(parent)
	endDeadline := func() {}
	if deadline, ok := parent.Deadline(); ok {
		base, endDeadline = context.WithDeadline(base, deadline)
	}
	immediate, cancelWork := context.WithCancelCause(base)
	grace, cancelGrace := context.WithCancelCause(base)
	var mu sync.Mutex
	var timer *time.Timer
	closed := false
	begin := func() {
		mu.Lock()
		defer mu.Unlock()
		if closed || timer != nil {
			return
		}
		if errors.Is(context.Cause(parent), ErrTransportStopped) {
			cancelWork(ErrTransportStopped)
			cancelGrace(ErrTransportStopped)
			return
		}
		timer = time.AfterFunc(shutdownTimeout, func() { cancelGrace(context.DeadlineExceeded) })
		cancelWork(ErrShutdown)
	}
	unwatch := context.AfterFunc(parent, begin)
	observeStop = func() {
		if parent.Err() != nil {
			begin()
		}
	}
	observeStop()
	return WithShutdownGrace(immediate, grace), grace, observeStop, func() {
		unwatch()
		mu.Lock()
		defer mu.Unlock()
		closed = true
		if timer != nil {
			timer.Stop()
		}
		cancelWork(context.Canceled)
		cancelGrace(context.Canceled)
		endDeadline()
	}
}

// FinalDelivery preserves the turn deadline and allows a saved, validated final
// reply to finish under the service output budget.
func FinalDelivery(ctx context.Context, saved bool) (context.Context, func()) {
	if saved {
		return keepDispatchedWork(ctx)
	}
	return ctx, func() {}
}
