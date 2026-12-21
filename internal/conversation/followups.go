package conversation

import (
	"context"
	"strings"

	"flashclaw/internal/tracing"
)

type followUpKey struct{}

// HasFollowUpSource distinguishes a queued dialogue round from standalone
// inference (including compaction), which has no inbox to regroup on a 429.
func HasFollowUpSource(ctx context.Context) bool {
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	return source.take != nil || source.inputs != nil
}

// WithFollowUpSource supplies pending user messages at model request boundaries.
// The source must not block waiting for new input. Calls are serial within a reply.
func WithFollowUpSource(ctx context.Context, take func() ([]string, error)) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, followUpSource{take: take})
}

type followUpSource struct {
	take   func() ([]string, error)
	inputs func() ([]UserInput, error)
}

// WithUserInputFollowUpSource accepts separately framed reply references.
func WithUserInputFollowUpSource(ctx context.Context, take func() ([]UserInput, error)) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, followUpSource{inputs: take})
}

func (source followUpSource) collect() ([]UserInput, []string, error) {
	var inputs []UserInput
	if source.inputs != nil {
		batch, err := source.inputs()
		if err != nil {
			return nil, nil, err
		}
		inputs = batch
	} else if source.take != nil {
		batch, err := source.take()
		if err != nil {
			return nil, nil, err
		}
		for _, text := range batch {
			inputs = append(inputs, UserInput{Text: text})
		}
	}
	var accepted []UserInput
	var model []string
	for _, input := range inputs {
		input = input.normalized()
		if text := input.ModelText(); text != "" {
			accepted = append(accepted, input)
			model = append(model, text)
		}
	}
	return accepted, model, nil
}

// TakeFollowUps returns newly available user messages in arrival order.
// Providers call it only when preparing a request, not while processing its response.
// An error terminates the reply immediately.
func TakeFollowUps(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	if source.inputs == nil {
		if source.take == nil {
			return nil, nil
		}
		return source.take()
	}
	_, model, err := source.collect()
	return model, err
}

type followUpObserverKey struct{}

// WithFollowUpObserver reports each nonempty batch after Session saves it.
func WithFollowUpObserver(ctx context.Context, report func()) context.Context {
	return context.WithValue(ctx, followUpObserverKey{}, report)
}

type savedFollowUpTurnObserverKey struct{}

// WithSavedFollowUpTurnObserver reports the native row only after the batch saves.
func WithSavedFollowUpTurnObserver(ctx context.Context, report func(int64)) context.Context {
	return context.WithValue(ctx, savedFollowUpTurnObserverKey{}, report)
}

func (s *Session) withPersistedFollowUps(ctx context.Context, id *int64) context.Context {
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	if source.take == nil && source.inputs == nil {
		return ctx
	}
	return WithFollowUpSource(ctx, func() ([]string, error) {
		if *id == 0 {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inputs, batch, err := source.collect()
		if err != nil || len(batch) == 0 {
			return nil, err
		}
		done := observeTurnPersistence(ctx)
		if store, ok := s.store.(interface {
			AddUserInputs(context.Context, Key, int64, []UserInput) error
		}); ok {
			err = store.AddUserInputs(ctx, s.key, *id, inputs)
		} else {
			err = s.store.AddTurnInputs(ctx, s.key, *id, strings.Join(batch, "\n\n"))
		}
		done()
		if err != nil {
			tracing.Persistence(ctx, "history.add_inputs", "failed")
			return nil, &sessionError{ErrHistory, "add turn inputs", err}
		}
		tracing.Persistence(ctx, "history.add_inputs", "saved")
		if report, _ := ctx.Value(savedFollowUpTurnObserverKey{}).(func(int64)); report != nil {
			report(*id)
		}
		if report, _ := ctx.Value(followUpObserverKey{}).(func()); report != nil {
			report()
		}
		return batch, nil
	})
}
