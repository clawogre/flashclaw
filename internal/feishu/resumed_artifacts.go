package feishu

import (
	"context"
	"strings"

	"flashclaw/internal/conversation"
)

type resumedArtifactQueueKey struct{}

func (b bot) resumedShellArtifacts(ctx context.Context, mapping feishuMapping, jobScope conversation.ShellJobScope, jobID string) (*artifactTurn, incoming, []conversation.AuthoredInput, func(context.Context) bool, *conversation.DeliveryReview) {
	if b.scoped == nil {
		return nil, incoming{}, nil, nil, nil
	}
	history := b.scoped.History
	origin, err := history.ClaimedShellOrigin(ctx, jobScope, jobID)
	if err != nil || origin == 0 {
		return nil, incoming{}, nil, nil, nil
	}
	queue, _ := ctx.Value(resumedArtifactQueueKey{}).(queuedTurnContext)
	var review *conversation.DeliveryReview
	turn, in, inputs, current := b.resumedArtifactsReviewed(ctx, mapping, jobScope, origin, "\x00shell_completion\x00"+jobID, queue, func(request context.Context) bool {
		current, err := history.ClaimedShellOrigin(request, jobScope, jobID)
		return err == nil && current == origin
	}, 0, nil, &review)
	return turn, in, inputs, current, review
}

func (b bot) resumedArtifacts(ctx context.Context, mapping feishuMapping, jobScope conversation.ShellJobScope, origin int64, suffix string, queue queuedTurnContext, authorize func(context.Context) bool) (*artifactTurn, incoming, []conversation.AuthoredInput, func(context.Context) bool) {
	return b.resumedArtifactsWithFollowUps(ctx, mapping, jobScope, origin, suffix, queue, authorize, 0, nil)
}

func (b bot) resumedArtifactsWithFollowUps(ctx context.Context, mapping feishuMapping, jobScope conversation.ShellJobScope, origin int64, suffix string, queue queuedTurnContext, authorize func(context.Context) bool, evaluated int64, saved []string) (*artifactTurn, incoming, []conversation.AuthoredInput, func(context.Context) bool) {
	return b.resumedArtifactsReviewed(ctx, mapping, jobScope, origin, suffix, queue, authorize, evaluated, saved, nil)
}

func (b bot) resumedArtifactsReviewed(ctx context.Context, mapping feishuMapping, jobScope conversation.ShellJobScope, origin int64, suffix string, queue queuedTurnContext, authorize func(context.Context) bool, evaluated int64, saved []string, review **conversation.DeliveryReview) (*artifactTurn, incoming, []conversation.AuthoredInput, func(context.Context) bool) {
	workspace := b.imageImportWorkspace(mapping.Scope)
	if origin == 0 || b.scoped == nil || b.artifactAPI == nil || workspace == "" {
		return nil, incoming{}, nil, nil
	}
	history := b.scoped.History
	var reviewed *conversation.DeliveryReview
	if review != nil {
		if !b.matchesAuthorizedScope(ctx, mapping.Key, mapping.Scope) || !authorize(ctx) {
			return nil, incoming{}, nil, nil
		}
		later, err := history.LaterDeliveryInputs(ctx, jobScope, origin, evaluated)
		if err != nil {
			return nil, incoming{}, nil, nil
		}
		reviewed = conversation.NewDeliveryReview(later)
	}
	stillCurrent := func(request context.Context) bool {
		if request.Err() != nil || !b.matchesAuthorizedScope(request, mapping.Key, mapping.Scope) || !authorize(request) {
			return false
		}
		generation, err := history.ShellGeneration(request, jobScope.Key)
		if err != nil || generation != jobScope.Generation {
			return false
		}
		if queue.inbox != nil && queue.scope == mapping.Scope {
			queue.inbox.mu.Lock()
			pending := false
			for _, work := range queue.lane.waiting {
				if work.message.id != "" {
					pending = true
					break
				}
			}
			queue.inbox.mu.Unlock()
			if pending {
				return false
			}
		}
		if review != nil {
			later, err := history.LaterDeliveryInputs(request, jobScope, origin, evaluated)
			return err == nil && reviewed.Matches(later)
		}
		newer, err := history.HasOtherNewerAuthoredInput(request, mapping.Key, origin, evaluated)
		return err == nil && !newer
	}
	if !stillCurrent(ctx) {
		return nil, incoming{}, nil, nil
	}
	inputs, err := history.AuthoredInputsForTurn(ctx, jobScope, origin)
	if err != nil || len(inputs) == 0 {
		return nil, incoming{}, nil, nil
	}
	var sourceIDs []string
	seen := make(map[string]bool)
	for _, input := range inputs {
		if !messageID.MatchString(input.MessageID) {
			return nil, incoming{}, nil, nil
		}
		if !seen[input.MessageID] {
			sourceIDs = append(sourceIDs, input.MessageID)
			seen[input.MessageID] = true
		}
	}
	for _, id := range saved {
		if !messageID.MatchString(id) {
			return nil, incoming{}, nil, nil
		}
		if !seen[id] {
			sourceIDs = append(sourceIDs, id)
			seen[id] = true
		}
	}
	dataRoot, err := b.scoped.FeishuDataRoot(ctx)
	if err != nil {
		return nil, incoming{}, nil, nil
	}
	// Use the same dedupe keys as the original foreground turn, including
	// when its receipt was inconclusive. Keep the original message ID for logs.
	in := incoming{chat: mapping.Scope.ChatID, id: sourceIDs[0], replyUUIDSuffix: suffix}
	turn := newArtifactTurn(workspace, dataRoot, mapping.Scope, incoming{})
	for _, id := range sourceIDs {
		turn.observeSource(id)
	}
	if review != nil {
		*review = reviewed
	}
	return turn, in, inputs, stillCurrent
}

func appendResumedArtifactHold(reply string) string {
	return strings.TrimSpace(reply + "\n\n附件未发送：此任务之后已有新消息，或无法复核原交付条件。")
}
