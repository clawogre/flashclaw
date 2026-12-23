package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
	"flashclaw/internal/workspace"

	"go.uber.org/zap"
)

// WithIncognitoPrompts configures per-session user prompts separately from
// built-in channel rules and the standard model's workspace memory prompt.
func WithIncognitoPrompts(dir string, base func(string) string) ChannelOption {
	return func(c *Channels) { c.workspaceDir, c.incognitoBase = dir, base }
}

type PromptChoice struct {
	Name     string `json:"name"`
	Selected bool   `json:"selected,omitempty"`
}

type IncognitoMenu struct {
	Token     string
	Revision  int64
	Choices   []PromptChoice
	Confirmed bool
	requestID int64
}

func (h *TextHistory) ResetIncognito(ctx context.Context, key conversation.Key, receipt int64) error {
	if err := h.check(ctx, key); err != nil {
		return err
	}
	if receipt != 0 {
		row, err := h.store.readQueries.GetIncognito(ctx, h.scope.id)
		if err == nil && row.RequestID == receipt {
			// Replay the existing menu, including any choices already toggled.
			return h.store.reset(ctx, h.scope, time.Now(), &db.StartIncognitoParams{ConversationID: h.scope.id, RequestID: receipt})
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	names, err := workspace.PromptNames(h.workspaceDir)
	if err != nil {
		return fmt.Errorf("list incognito prompts: %w", err)
	}
	choices := make([]PromptChoice, 0, len(names))
	for _, name := range names {
		choices = append(choices, PromptChoice{Name: name})
	}
	data, err := json.Marshal(choices)
	if err != nil {
		return err
	}
	return h.store.reset(ctx, h.scope, time.Now(), &db.StartIncognitoParams{ConversationID: h.scope.id, Token: generatedid.New(generatedid.Menu), Choices: string(data), RequestID: receipt})
}

func (h *TextHistory) IncognitoMenu(ctx context.Context, key conversation.Key) (IncognitoMenu, error) {
	if err := h.check(ctx, key); err != nil {
		return IncognitoMenu{}, err
	}
	return h.store.incognitoMenu(ctx, h.scope)
}

func (s *Store) incognitoMenu(ctx context.Context, scope Scope) (IncognitoMenu, error) {
	row, err := s.queries.GetIncognito(ctx, scope.id)
	if errors.Is(err, sql.ErrNoRows) {
		return IncognitoMenu{}, nil
	}
	if err != nil {
		return IncognitoMenu{}, err
	}
	menu := IncognitoMenu{Token: row.Token, Revision: row.Revision, Confirmed: row.Prompt.Valid, requestID: row.RequestID}
	err = json.Unmarshal([]byte(row.Choices), &menu.Choices)
	return menu, err
}

func (h *TextHistory) SessionPrompt(ctx context.Context, key conversation.Key) (string, bool, error) {
	if err := h.check(ctx, key); err != nil {
		return "", false, err
	}
	prompt, err := h.store.readQueries.IncognitoPrompt(ctx, h.scope.id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !prompt.Valid {
		return "", false, conversation.ErrPromptSelectionPending
	}
	base := ""
	if h.incognitoBase != nil {
		base = h.incognitoBase(h.identity.Channel)
	}
	if prompt.String == "" {
		return base, true, nil
	}
	if base == "" {
		return prompt.String, true, nil
	}
	return prompt.String + "\n\n" + base, true, nil
}

// AwaitPromptSelection keeps the first pending input claimed by its existing
// worker until an authorized platform callback commits the prompt selection.
// A transient read failure is not a verdict: retain the head of the queue and
// retry in place. Reset and shutdown can still cancel the wait.
func (h *TextHistory) AwaitPromptSelection(ctx context.Context, key conversation.Key) error {
	return awaitPromptSelection(ctx, h.promptChanged, func() error {
		_, _, err := h.SessionPrompt(ctx, key)
		return err
	})
}

func awaitPromptSelection(ctx context.Context, signal func() <-chan struct{}, load func() error) error {
	var retry time.Duration
	for ctx.Err() == nil {
		var changed <-chan struct{}
		if signal != nil {
			changed = signal()
		}
		err := load()
		switch {
		case err == nil || errors.Is(err, ErrNotFound):
			return err
		case errors.Is(err, conversation.ErrPromptSelectionPending):
			retry = 0
			select {
			case <-ctx.Done():
			case <-changed:
			}
		default:
			if retry == 0 && ctx.Err() == nil {
				servicelog.Debug(ctx, "retrying session prompt lookup", zap.Error(err))
			}
			retry = clampPromptRetry(retry)
			timer := time.NewTimer(retry)
			select {
			case <-timer.C:
			case <-ctx.Done():
			}
			timer.Stop()
		}
	}
	return ctx.Err()
}

func clampPromptRetry(previous time.Duration) time.Duration {
	return min(time.Second, max(100*time.Millisecond, 2*previous))
}

var ErrStalePromptSelection = errors.New("incognito prompt selection is stale")
var ErrPromptUnavailable = errors.New("selected prompt is no longer available")

// ChangeIncognito accepts only the current menu token and revision for this
// authorized native chat. The compare-and-swap rejects duplicate callbacks.
func (c *Channels) ChangeIncognito(ctx context.Context, identity Identity, authorize Authorize, token string, revision int64, action int) (IncognitoMenu, error) {
	scope, err := c.store.Lookup(ctx, identity, authorize)
	if err != nil {
		return IncognitoMenu{}, err
	}
	menu, err := c.store.incognitoMenu(ctx, scope)
	if err != nil {
		return IncognitoMenu{}, err
	}
	if menu.Token == "" || token != menu.Token || revision != menu.Revision || menu.Confirmed {
		return IncognitoMenu{}, ErrStalePromptSelection
	}
	var prompt sql.NullString
	var resultErr error
	switch {
	case action == -1:
		var names []string
		for _, choice := range menu.Choices {
			if choice.Selected {
				names = append(names, choice.Name)
			}
		}
		text, err := workspace.SelectedPrompts(c.workspaceDir, names)
		if err != nil {
			names, err = workspace.PromptNames(c.workspaceDir)
			if err != nil {
				return IncognitoMenu{}, ErrPromptUnavailable
			}
			menu.Choices = make([]PromptChoice, 0, len(names))
			for _, name := range names {
				menu.Choices = append(menu.Choices, PromptChoice{Name: name})
			}
			resultErr = ErrPromptUnavailable
		} else {
			prompt = sql.NullString{String: text, Valid: true}
		}
	case action >= 0 && action < len(menu.Choices):
		menu.Choices[action].Selected = !menu.Choices[action].Selected
	case action <= -2: // Pagination still retires the displayed revision.
	default:
		return IncognitoMenu{}, ErrStalePromptSelection
	}
	data, err := json.Marshal(menu.Choices)
	if err != nil {
		return IncognitoMenu{}, err
	}
	err = c.store.write(ctx, func(q *db.Queries) error {
		rows, err := q.UpdateIncognito(ctx, db.UpdateIncognitoParams{ConversationID: scope.id, Token: token, Revision: revision, Choices: string(data), Prompt: prompt})
		if err != nil {
			return err
		}
		if rows != 1 {
			return ErrStalePromptSelection
		}
		if prompt.Valid && menu.requestID != 0 {
			rows, err := q.DispatchPendingInput(ctx, db.DispatchPendingInputParams{ConversationID: scope.id, ID: menu.requestID})
			if err != nil {
				return err
			}
			if rows != 1 {
				return ErrStalePromptSelection
			}
			return q.PruneDispatchedInputs(ctx, scope.id)
		}
		return nil
	})
	if err != nil {
		return IncognitoMenu{}, err
	}
	menu.Confirmed = prompt.Valid
	if menu.Confirmed {
		c.mu.Lock()
		close(c.promptChanged)
		c.promptChanged = make(chan struct{})
		c.mu.Unlock()
	}
	menu.Revision++
	return menu, resultErr
}

// CurrentIncognito permits refreshing only the same menu, never a replacement.
func (c *Channels) CurrentIncognito(ctx context.Context, identity Identity, authorize Authorize, token string) (IncognitoMenu, error) {
	scope, err := c.store.Lookup(ctx, identity, authorize)
	if err != nil {
		return IncognitoMenu{}, err
	}
	menu, err := c.store.incognitoMenu(ctx, scope)
	if err != nil {
		return IncognitoMenu{}, err
	}
	if menu.Token == "" || menu.Token != token {
		return IncognitoMenu{}, ErrStalePromptSelection
	}
	return menu, nil
}

func (c *Channels) promptSelectionSignal() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.promptChanged
}
