package conversation

import (
	"context"
	"errors"
	"strings"

	"flashclaw/internal/tracing"
)

type followUpKey struct{}

// HasFollowUpSource distinguishes a queued dialogue round from standalone
// inference (including compaction), which has no inbox to regroup on a 429.
func HasFollowUpSource(ctx context.Context) bool {
	return userInputFollowUpSource(ctx) != nil
}

// WithUserInputFollowUpSource supplies pending user messages at model request
// boundaries, including separately framed replies and images. The source
// must not block waiting for new input. Calls are serial within a reply.
func WithUserInputFollowUpSource(ctx context.Context, take func() ([]UserInput, error)) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, take)
}

func userInputFollowUpSource(ctx context.Context) func() ([]UserInput, error) {
	take, _ := ctx.Value(followUpKey{}).(func() ([]UserInput, error))
	return take
}

func collectFollowUps(take func() ([]UserInput, error)) ([]UserInput, error) {
	if take == nil {
		return nil, nil
	}
	inputs, err := take()
	if err != nil {
		return nil, err
	}
	var accepted []UserInput
	for _, input := range inputs {
		input = input.normalized()
		if input.Text != "" || len(input.ImageIDs) != 0 {
			accepted = append(accepted, input)
		}
	}
	return accepted, nil
}

// TakeFollowUpMessages collects normalized follow-ups as model input.
func TakeFollowUpMessages(ctx context.Context) ([]Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inputs, err := collectFollowUps(userInputFollowUpSource(ctx))
	if err != nil {
		return nil, err
	}
	var messages []Message
	for _, input := range inputs {
		message := Message{Role: "user", Content: input.ModelText(), ImageIDs: input.ImageIDs}
		if len(input.ImageIDs) > 0 {
			message.ScopedImageIDs = scopedImageReferences(ctx)
			message.LabelImageIDs = !imageReplayOnly(ctx)
		}
		messages = append(messages, message)
	}
	return messages, nil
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
	take := userInputFollowUpSource(ctx)
	if take == nil {
		return ctx
	}
	return WithUserInputFollowUpSource(ctx, func() ([]UserInput, error) {
		if *id == 0 {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inputs, err := collectFollowUps(take)
		if err != nil || len(inputs) == 0 {
			return nil, err
		}
		done := observeTurnPersistence(ctx)
		if store, ok := s.store.(interface {
			AddUserInputs(context.Context, Key, int64, []UserInput) error
		}); ok {
			err = store.AddUserInputs(ctx, s.key, *id, inputs)
		} else {
			var texts []string
			for _, input := range inputs {
				if len(input.ImageIDs) != 0 {
					err = errors.New("history does not support image inputs")
					break
				}
				texts = append(texts, input.ModelText())
			}
			if err == nil {
				err = s.store.AddTurnInputs(ctx, s.key, *id, strings.Join(texts, "\n\n"))
			}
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
		return inputs, nil
	})
}
