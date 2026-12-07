package feishu

import (
	"context"
	"errors"
	"slices"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
)

const shellCompletionMappingPage = 8

// shellCompletionSource offers wakes on each scheduler pass while durable work
// remains. Queue acceptance does not survive cancellation and is not a claim.
func (h *History) shellCompletionSource(tryWake enqueueShellRecoveryWake) timers.Source {
	return timers.Source{
		Discover: func(ctx context.Context, _ time.Time, cursor int64) ([]timers.Target, int64, error) {
			page, err := h.writer.ListFeishuMappings(ctx, h.cfg.AppID, h.cfg.UserOpenID, cursor, shellCompletionMappingPage)
			if err != nil {
				return nil, cursor, errors.New("discover Feishu shell completion mappings")
			}
			targets := make([]timers.Target, 0, len(page))
			for _, mapping := range page {
				if !h.authorizeShellScope(ctx, mapping.Scope) {
					continue
				}
				targets = append(targets, timers.Target{
					ID: int64(mapping.Key.ThreadID),
					Open: func(ctx context.Context) (timers.Operations, error) {
						bound, err := h.writer.BindFeishuShellRecovery(ctx, mapping.Key, mapping.Scope, h.authorizeShellScope)
						if err != nil {
							return timers.Operations{}, errors.New("open Feishu shell completion mapping")
						}
						return timers.Operations{Pending: func(ctx context.Context) ([]int, error) {
							pending, err := bound.HasPendingShellCompletions(ctx)
							if err != nil {
								return nil, errors.New("inspect pending Feishu shell completions")
							}
							if !pending {
								return nil, nil
							}
							return []int{mapping.Key.ThreadID}, nil
						}}, nil
					},
					Wake: func(ctx context.Context, _ int) {
						if h.authorizeShellScope(ctx, mapping.Scope) {
							tryWake(ctx, mapping)
						}
					},
				})
			}
			var next int64
			if len(page) == shellCompletionMappingPage {
				next = -int64(page[len(page)-1].Key.ThreadID)
			}
			return targets, next, nil
		},
	}
}

// deliverShellCompletion claims one event from the original mapping. A
// delivery error leaves the claim consumed because the send may have succeeded.
func (h *History) deliverShellCompletion(ctx context.Context, mapping sqlite.FeishuMapping, deliver func(context.Context, sqlite.FeishuMapping, conversation.ShellCompletion) error) error {
	events, err := h.claimShellCompletions(ctx, mapping, 1)
	if err != nil || len(events) == 0 {
		return err
	}
	return deliver(ctx, mapping, events[0])
}

// Both request checkpoints and standalone wakes consume from the same durable queue.
func (h *History) claimShellCompletions(ctx context.Context, mapping sqlite.FeishuMapping, limit int) ([]conversation.ShellCompletion, error) {
	bound, err := h.writer.BindFeishuShellRecovery(ctx, mapping.Key, mapping.Scope, h.authorizeShellScope)
	if err != nil {
		return nil, err
	}
	return bound.ClaimShellCompletions(ctx, limit)
}

// The lane serializes turns. Leave the wake pinned even after a claim so rows
// outside the request budget still have an independent delivery path.
func (turn queuedTurnContext) withShellCompletions(ctx context.Context, mapping sqlite.FeishuMapping, h *History, claimed *bool) context.Context {
	if turn.inbox == nil || turn.scope != mapping.Scope {
		return ctx
	}
	return conversation.WithShellCompletionSource(ctx, func(limit int) ([]conversation.ShellCompletion, error) {
		turn.inbox.mu.Lock()
		l := turn.lane
		ready := l.shell != nil && *l.shell == mapping && l.shellAhead == 0
		turn.inbox.mu.Unlock()
		if !ready {
			return nil, nil
		}
		events, err := h.claimShellCompletions(ctx, mapping, limit)
		if len(events) > 0 {
			*claimed = true
		}
		return events, err
	})
}

// Match the inbound private-chat rule as well as the current group allowlist.
func (h *History) authorizeShellScope(ctx context.Context, scope sqlite.FeishuScope) bool {
	return h.authorize(ctx, scope) && chatID.MatchString(scope.ChatID) &&
		(scope.ChatKind != "p2p" || !slices.Contains(h.cfg.GroupChatIDs, scope.ChatID))
}
