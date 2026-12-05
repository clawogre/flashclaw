package conversation

import (
	"context"
	"errors"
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

func IsShutdown(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), ErrShutdown)
}

type shutdownGraceContext struct {
	context.Context
	values context.Context
}

func (c shutdownGraceContext) Value(key any) any { return c.values.Value(key) }

// ShutdownGrace is for service-owned output such as Telegram shutdown progress.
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
