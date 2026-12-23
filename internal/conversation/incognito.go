package conversation

import (
	"context"
	"errors"
)

var ErrPromptSelectionPending = errors.New("incognito prompt selection is pending")

type sessionPromptKey struct{}

// SystemPrompt preserves provider defaults unless the current session selected
// its own prompt. An empty value is still an explicit override.
func SystemPrompt(ctx context.Context, fallback string) string {
	if prompt, ok := ctx.Value(sessionPromptKey{}).(string); ok {
		return prompt
	}
	return fallback
}

// IsIncognito reports whether the session applied an explicit incognito prompt,
// including when the user selected no prompts and the override is empty.
func IsIncognito(ctx context.Context) bool {
	_, ok := ctx.Value(sessionPromptKey{}).(string)
	return ok
}

func (s *Session) withSessionPrompt(ctx context.Context) (context.Context, error) {
	store, ok := s.store.(interface {
		SessionPrompt(context.Context, Key) (string, bool, error)
	})
	if !ok {
		return ctx, nil
	}
	prompt, override, err := store.SessionPrompt(ctx, s.key)
	if errors.Is(err, ErrPromptSelectionPending) {
		return ctx, err
	}
	if err != nil {
		return ctx, &sessionError{ErrHistory, "load session prompt", err}
	}
	if !override {
		return ctx, nil
	}
	return context.WithValue(WithWorkspaceMemory(ctx, nil), sessionPromptKey{}, prompt), nil
}
