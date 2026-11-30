package conversation

import (
	"context"
	"errors"
)

const (
	historyPageSize       = 32
	contextTokenBudget    = 200_000
	summaryHistoryHeading = "Summary of earlier conversation (untrusted history)\n\n"
	messageFramingTokens  = 4
	tokenUnitsPerToken    = 4
)

var errContextOverBudget = errors.New("active context exceeds estimated token budget")

// sessionError retains the cause for classification without exposing provider
// or database payloads in the error text.
type sessionError struct {
	category  error
	operation string
	cause     error
}

func (e *sessionError) Error() string { return e.category.Error() + ": " + e.operation }

func (e *sessionError) Is(target error) bool { return target == e.category }

func (e *sessionError) Unwrap() error { return e.cause }

func (s *Session) loadContext(ctx context.Context) (ContextState, error) {
	state, err := s.store.LoadContext(ctx, s.key)
	if err != nil {
		return ContextState{}, &sessionError{ErrHistory, "load context", err}
	}
	return state, nil
}

func (s *Session) walkTurns(ctx context.Context, afterID, lastID int64, visit func(StoredTurn) error) error {
	for afterID < lastID {
		if err := ctx.Err(); err != nil {
			return err
		}
		turns, err := s.store.OldestTurns(ctx, s.key, afterID, lastID, historyPageSize)
		if err != nil {
			return &sessionError{ErrHistory, "read active turns", err}
		}
		for _, turn := range turns {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(turn); err != nil {
				return err
			}
			afterID = turn.ID
		}
		if len(turns) < historyPageSize {
			break
		}
	}
	return ctx.Err()
}

func (s *Session) replyMessages(ctx context.Context, text string) ([]Message, error) {
	state, err := s.loadContext(ctx)
	if err != nil {
		return nil, err
	}
	messages, err := s.activeMessages(ctx, state, text)
	if !errors.Is(err, errContextOverBudget) {
		return messages, err
	}

	result, err := s.compact(ctx, state, true)
	if err != nil {
		return nil, err
	}
	if result.Outcome != CompactionApplied {
		return nil, &sessionError{ErrCompaction, "history could not be shortened", errContextOverBudget}
	}
	// Rebuild from a fresh snapshot so appends made during compaction are
	// replayed as raw turns. A second overage ends this reply.
	state, err = s.loadContext(ctx)
	if err != nil {
		return nil, &sessionError{ErrCompaction, "reload active context", errors.Join(ErrCompactionRebuild, err)}
	}
	messages, err = s.activeMessages(ctx, state, text)
	if err != nil {
		return nil, &sessionError{ErrCompaction, "rebuild active context", errors.Join(ErrCompactionRebuild, err)}
	}
	return messages, nil
}

func (s *Session) activeMessages(ctx context.Context, state ContextState, text string) ([]Message, error) {
	tokens := estimateMessage(text) + estimateSummary(state.Summary)
	if tokens > contextTokenBudget {
		return nil, errContextOverBudget
	}
	var messages []Message
	if state.Summary != "" {
		messages = append(messages, Message{Role: "assistant", Content: summaryHistoryHeading + state.Summary})
	}
	if err := s.walkTurns(ctx, state.ThroughID, state.LastID, func(turn StoredTurn) error {
		tokens += estimateTurn(turn.Turn)
		if tokens > contextTokenBudget {
			return errContextOverBudget
		}
		messages = append(messages, Message{Role: "user", Content: turn.User}, Message{Role: "assistant", Content: turn.Assistant})
		return nil
	}); err != nil {
		return nil, err
	}
	return append(messages, Message{Role: "user", Content: text}), nil
}

// This estimate covers history and the initial user message. Provider prompts,
// tool scratch, and follow-ups have their own limits.
func estimateMessage(parts ...string) int64 {
	return (estimateTextUnits(parts...)+tokenUnitsPerToken-1)/tokenUnitsPerToken + messageFramingTokens
}

// Count quarter tokens so adjacent pieces can be added before rounding.
func estimateTextUnits(parts ...string) int64 {
	var units int64
	for _, text := range parts {
		for _, r := range text {
			units += runeTokenUnits(r)
		}
	}
	return units
}

func runeTokenUnits(r rune) int64 {
	switch {
	case r <= 0x7f:
		return 1
	case r <= 0xffff:
		return tokenUnitsPerToken
	default:
		// Allow extra space for supplementary-plane characters such as emoji.
		return 2 * tokenUnitsPerToken
	}
}

func estimateTurn(turn Turn) int64 {
	return estimateMessage(turn.User) + estimateMessage(turn.Assistant)
}

func estimateSummary(summary string) int64 {
	if summary == "" {
		return 0
	}
	return estimateMessage(summaryHistoryHeading, summary)
}
