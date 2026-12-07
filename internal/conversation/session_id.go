package conversation

import (
	"context"
	"errors"
	"fmt"

	"flashclaw/internal/generatedid"
)

type sessionIDKey struct{}

// ErrNoSessionIDScope indicates that no persistent session ID resolver is bound.
var ErrNoSessionIDScope = errors.New("session ID scope is unavailable")

type sessionIDBinding struct {
	key  Key
	load func(context.Context) (string, error)
}

// WithSessionID binds lazy ID resolution to this session's persistence scope.
func (s *Session) WithSessionID(ctx context.Context) context.Context {
	binding := sessionIDBinding{key: s.key}
	if store, ok := s.store.(interface {
		SessionID(context.Context, Key) (string, error)
	}); ok {
		binding.load = func(ctx context.Context) (string, error) {
			return store.SessionID(ctx, s.key)
		}
	}
	return context.WithValue(ctx, sessionIDKey{}, binding)
}

// WithSessionIDFrom carries the model turn's scope into a separately bound tool context.
func WithSessionIDFrom(ctx, turn context.Context) context.Context {
	binding, _ := turn.Value(sessionIDKey{}).(sessionIDBinding)
	return context.WithValue(ctx, sessionIDKey{}, binding)
}

// SessionID resolves and validates a persistent ID for the current scope.
func SessionID(ctx context.Context) (string, error) {
	binding, _ := ctx.Value(sessionIDKey{}).(sessionIDBinding)
	return binding.resolve(ctx)
}

// SessionIDFor resolves a persistent ID only when the bound scope matches key.
func SessionIDFor(ctx context.Context, key Key) (string, error) {
	binding, _ := ctx.Value(sessionIDKey{}).(sessionIDBinding)
	if binding.load != nil && binding.key != key {
		return "", errors.New("session ID scope does not match tool scope")
	}
	return binding.resolve(ctx)
}

func (b sessionIDBinding) resolve(ctx context.Context) (string, error) {
	if b.load == nil {
		return "", ErrNoSessionIDScope
	}
	id, err := b.load(ctx)
	if err != nil {
		return "", fmt.Errorf("resolve session ID: %w", err)
	}
	if !generatedid.Valid(generatedid.Session, id) {
		return "", errors.New("invalid session ID")
	}
	return id, nil
}
