package feishu

import (
	"context"
	"strings"

	"flashclaw/internal/conversation"
)

type resumedArtifactQueueKey struct{}

func (b bot) resumedShellArtifacts(ctx context.Context, mapping feishuMapping, jobScope conversation.ShellJobScope, jobID string) (*artifactTurn, incoming, []conversation.AuthoredInput, func(context.Context) bool) {
	workspace := b.imageImportWorkspace(mapping.Scope)
	if b.scoped == nil || b.artifactAPI == nil || workspace == "" {
		return nil, incoming{}, nil, nil
	}
	history := b.scoped.History
	origin, err := history.ClaimedShellOrigin(ctx, jobScope, jobID)
	if err != nil || origin == 0 {
		return nil, incoming{}, nil, nil
	}
	stillCurrent := func(request context.Context) bool {
		if !b.matchesAuthorizedScope(request, mapping.Key, mapping.Scope) {
			return false
		}
		current, err := history.ClaimedShellOrigin(request, jobScope, jobID)
		if err != nil || current != origin {
			return false
		}
		queue, _ := ctx.Value(resumedArtifactQueueKey{}).(queuedTurnContext)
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
		newer, err := history.HasNewerAuthoredInput(request, mapping.Key, origin)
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
	dataRoot, err := b.scoped.FeishuDataRoot(ctx)
	if err != nil {
		return nil, incoming{}, nil, nil
	}
	// Use the same dedupe keys as the original foreground turn, including
	// when its receipt was inconclusive. Keep the original message ID for logs.
	in := incoming{chat: mapping.Scope.ChatID, id: sourceIDs[0], replyUUIDSuffix: "\x00shell_completion\x00" + jobID}
	turn := newArtifactTurn(workspace, dataRoot, mapping.Scope, incoming{})
	for _, id := range sourceIDs {
		turn.observeSource(id)
	}
	return turn, in, inputs, stillCurrent
}

func appendResumedArtifactHold(reply string) string {
	return strings.TrimSpace(reply + "\n\n附件未发送：此任务之后已有新消息，或无法复核原交付条件。")
}
