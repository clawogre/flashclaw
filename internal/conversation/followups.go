package conversation

import (
	"context"
	"strings"

	"flashclaw/internal/tracing"
)

type followUpKey struct{}

// WithFollowUpSource supplies pending user messages at model or tool boundaries.
// The source must not block waiting for new input. Calls are serial within a reply.
func WithFollowUpSource(ctx context.Context, take func() ([]string, error)) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, followUpSource{take: take})
}

type followUpSource struct {
	take      func() ([]string, error)
	formatted bool
}

// WithUserInputFollowUpSource accepts separately framed reply references.
func WithUserInputFollowUpSource(ctx context.Context, take func() ([]UserInput, error)) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, followUpSource{formatted: true, take: func() ([]string, error) {
		inputs, err := take()
		if err != nil {
			return nil, err
		}
		var batch []string
		for _, input := range inputs {
			if text := input.formatted(); text != "" {
				batch = append(batch, text)
			}
		}
		return batch, nil
	}})
}

// TakeFollowUps returns newly available user messages in arrival order.
// Providers call it before new work and before accepting a generated answer.
// An error terminates the reply immediately.
func TakeFollowUps(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	if source.take == nil {
		return nil, nil
	}
	return source.take()
}

type followUpObserverKey struct{}

// WithFollowUpObserver reports each nonempty batch after Session saves it.
func WithFollowUpObserver(ctx context.Context, report func()) context.Context {
	return context.WithValue(ctx, followUpObserverKey{}, report)
}

func (s *Session) withPersistedFollowUps(ctx context.Context, id *int64) context.Context {
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	if source.take == nil {
		return ctx
	}
	return WithFollowUpSource(ctx, func() ([]string, error) {
		if *id == 0 {
			return nil, nil
		}
		batch, err := TakeFollowUps(ctx)
		if err != nil {
			return nil, err
		}
		// Structured inputs were already limited before encoding the reference.
		if !source.formatted {
			var limited []string
			for _, raw := range batch {
				if message := limit(strings.TrimSpace(raw)); message != "" {
					limited = append(limited, message)
				}
			}
			batch = limited
		}
		if len(batch) == 0 {
			return nil, nil
		}
		done := observeTurnPersistence(ctx)
		err = s.store.AddTurnInputs(ctx, s.key, *id, strings.Join(batch, "\n\n"))
		done()
		if err != nil {
			tracing.Persistence(ctx, "history.add_inputs", "failed")
			return nil, &sessionError{ErrHistory, "add turn inputs", err}
		}
		tracing.Persistence(ctx, "history.add_inputs", "saved")
		if report, _ := ctx.Value(followUpObserverKey{}).(func()); report != nil {
			report()
		}
		return batch, nil
	})
}
