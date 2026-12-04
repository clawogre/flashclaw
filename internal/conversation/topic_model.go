package conversation

import (
	"context"
	"errors"
	"fmt"
)

// ErrTopicModelUnavailable identifies a fixed selection that requires user action.
var ErrTopicModelUnavailable = errors.New("所选模型不可用，请使用 /models 重选")

type TopicModelStore interface {
	TopicModel(context.Context, Key) (string, error)
	SetTopicModel(context.Context, Key, string) error
}

type TopicModelResolver interface {
	ResolveTopicModel(string) (Model, error)
}

func (s *Session) forTopicModel(ctx context.Context) (*Session, error) {
	resolver, enabled := s.model.(TopicModelResolver)
	store, persisted := s.store.(TopicModelStore)
	if !enabled || !persisted {
		return s, nil
	}
	endRead := observeTurnPersistence(ctx)
	ref, err := store.TopicModel(ctx, s.key)
	endRead()
	if err != nil {
		return nil, fmt.Errorf("resolve topic model: %w", err)
	}
	if ref == "" {
		return s, nil
	}
	selected, err := resolver.ResolveTopicModel(ref)
	if err != nil {
		return nil, err
	}
	copy := *s
	copy.model = selected
	return &copy, nil
}
