package conversation

import (
	"context"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/tracing"
)

type followUpKey struct{}

// WithFollowUpSource supplies pending user messages at model or tool boundaries.
// The source must not block waiting for new input. Calls are serial within a reply.
func WithFollowUpSource(ctx context.Context, take func() ([]string, error)) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, take)
}

// TakeFollowUps returns newly available user messages in arrival order.
// Providers call it before new work and before accepting a generated answer.
// An error terminates the reply immediately.
func TakeFollowUps(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	take, _ := ctx.Value(followUpKey{}).(func() ([]string, error))
	if take == nil {
		return nil, nil
	}
	return take()
}

type followUpObserverKey struct{}

// WithFollowUpObserver reports each nonempty batch after Session saves it.
func WithFollowUpObserver(ctx context.Context, report func()) context.Context {
	return context.WithValue(ctx, followUpObserverKey{}, report)
}

func (s *Session) withPersistedFollowUps(ctx context.Context, id int64) context.Context {
	if ctx.Value(followUpKey{}) == nil {
		return ctx
	}
	return WithFollowUpSource(ctx, func() ([]string, error) {
		rawBatch, err := TakeFollowUps(ctx)
		if err != nil {
			return nil, err
		}
		var batch []string
		for _, raw := range rawBatch {
			if message := limit(strings.TrimSpace(raw)); message != "" {
				batch = append(batch, message)
			}
		}
		if len(batch) == 0 {
			return nil, nil
		}
		if err := s.store.AddTurnInputs(ctx, s.key, id, strings.Join(batch, "\n\n")); err != nil {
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
