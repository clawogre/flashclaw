package conversation

import (
	"context"
	"errors"
	"fmt"
)

// ErrTopicModelUnavailable identifies a fixed selection that requires user action.
var ErrTopicModelUnavailable = errors.New("所选模型不可用，请使用 /models 重选")

type modelChoiceDefaultKey struct{}

// WithModelChoiceDefault carries the configured default for diagnostics only;
// it does not select or resolve a model.
func WithModelChoiceDefault(ctx context.Context, ref string) context.Context {
	return context.WithValue(ctx, modelChoiceDefaultKey{}, ref)
}

func DisplayModelRef(ctx context.Context, fixed string) string {
	if fixed != "" {
		return fixed
	}
	ref, _ := ctx.Value(modelChoiceDefaultKey{}).(string)
	return ref
}

type TopicModelStore interface {
	TopicModel(context.Context, Key) (ref, effort string, err error)
	SetTopicModel(context.Context, Key, string, string) error
}

type TopicModelResolver interface {
	ResolveTopicModel(string, string) (Model, error)
}

// WithTopicModelResolver returns a session with channel-specific model selection.
func (s *Session) WithTopicModelResolver(resolver TopicModelResolver) *Session {
	copy := *s
	copy.resolver = resolver
	return &copy
}

func (s *Session) forTopicModel(ctx context.Context) (*Session, error) {
	resolver := s.resolver
	if resolver == nil {
		resolver, _ = s.model.(TopicModelResolver)
	}
	store, persisted := s.store.(TopicModelStore)
	if resolver == nil || !persisted {
		return s, nil
	}
	endRead := observeTurnPersistence(ctx)
	ref, effort, err := store.TopicModel(ctx, s.key)
	endRead()
	if err != nil {
		return nil, fmt.Errorf("resolve topic model: %w", err)
	}
	if ref == "" {
		return s, nil
	}
	selected, err := resolver.ResolveTopicModel(ref, effort)
	if err != nil {
		return nil, err
	}
	copy := *s
	copy.model = selected
	return &copy, nil
}
