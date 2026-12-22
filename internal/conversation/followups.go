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

func (source followUpSource) collect() ([]UserInput, error) {
	var inputs []UserInput
	if source.inputs != nil {
		batch, err := source.inputs()
		if err != nil {
			return nil, err
		}
		inputs = batch
	} else if source.take != nil {
		batch, err := source.take()
		if err != nil {
			return nil, err
		}
		for _, text := range batch {
			inputs = append(inputs, UserInput{Text: text})
		}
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

// TakeFollowUps is the text view used by text-only callers.
func TakeFollowUps(ctx context.Context) ([]string, error) {
	messages, err := takeFollowUpMessages(ctx)
	if err != nil {
		return nil, err
	}
	return followUpTexts(messages), nil
}

func followUpTexts(messages []Message) []string {
	var texts []string
	for _, message := range messages {
		texts = append(texts, message.Content)
	}
	return texts
}

func takeFollowUpMessages(ctx context.Context) ([]Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	inputs, err := source.collect()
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
	source, _ := ctx.Value(followUpKey{}).(followUpSource)
	if source.take == nil && source.inputs == nil {
		return ctx
	}
	return WithUserInputFollowUpSource(ctx, func() ([]UserInput, error) {
		if *id == 0 {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inputs, err := source.collect()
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
