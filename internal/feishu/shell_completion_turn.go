package feishu

import (
	"context"
	"errors"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

// Keep the wake pinned so any events beyond the request budget can still be
// delivered independently. Claiming and recording in the current turn is atomic.
func (turn queuedTurnContext) withShellCompletions(ctx context.Context, mapping feishuMapping, b bot, claimed *bool) context.Context {
	if turn.inbox == nil || turn.scope != mapping.Scope {
		return ctx
	}
	return conversation.WithRecordedShellCompletionSource(ctx, func(ctx context.Context, id int64, limit int) ([]conversation.ShellCompletion, error) {
		turn.inbox.mu.Lock()
		l := turn.lane
		ready := l.shell != nil && *l.shell == mapping && l.shellAhead == 0
		turn.inbox.mu.Unlock()
		if !ready || !b.matchesAuthorizedScope(ctx, mapping.Key, mapping.Scope) {
			return nil, nil
		}
		generation, err := b.scoped.History.ShellGeneration(ctx, mapping.Key)
		if err != nil {
			return nil, err
		}
		_, events, err := b.scoped.History.ClaimShellExits(ctx, conversation.ShellJobScope{Key: mapping.Key, Generation: generation}, id, limit)
		*claimed = *claimed || len(events) > 0
		return events, err
	})
}

func (b bot) shellCompletionTurn(ctx context.Context, mapping feishuMapping) {
	ctx = conversation.WithFeishuShellCompletionHistory(turnContext{ctx})
	if err := b.deliverScopedShellCompletion(ctx, mapping); err != nil && ctx.Err() == nil {
		b.logger.Warn("Feishu shell completion delivery failed")
	}
}

func (b bot) deliverScopedShellCompletion(ctx context.Context, mapping feishuMapping) error {
	session, key, release, err := b.bindSession(ctx, mapping.Scope, true)
	if err != nil {
		return err
	}
	defer release()
	if key != mapping.Key {
		return errors.New("shell completion mapping changed")
	}
	generation, err := b.scoped.History.ShellGeneration(ctx, key)
	if err != nil {
		return err
	}
	id, events, err := b.scoped.History.ClaimShellExits(ctx, conversation.ShellJobScope{Key: key, Generation: generation}, 0, 1)
	if err != nil || len(events) == 0 {
		return err
	}
	return b.replyToClaimedShellCompletion(ctx, mapping, session, id, events[0])
}

func (b bot) replyToClaimedShellCompletion(ctx context.Context, mapping feishuMapping, session *conversation.Session, id int64, event conversation.ShellCompletion) error {
	var silent bool
	modelCtx := tools.WithDoNothing(tools.WithShellCompletionOnly(ctx), func(string) { silent = true })
	// Preserve typed history replay without exposing image or file tools.
	images, err := b.scopedImages(ctx, mapping.Key, mapping.Scope)
	b.warnImageReplay(err)
	modelCtx = conversation.WithImageReplayOnly(conversation.WithImageStore(modelCtx, images))
	reply, err := session.ReplyToClaimedShellCompletion(modelCtx, id, event)
	if err != nil || silent {
		return err
	}

	content := richText(reply)
	if err := b.scoped.Authorize(ctx, feishuIdentity(mapping.Scope), mapping.Key); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Job IDs are durable and unique in the store. Keep their send keys
	// independent of inbound message IDs and timer turn IDs.
	return b.shellPost(ctx, mapping.Scope.ChatID, "shell_completion\x00"+event.ID, content)
}
