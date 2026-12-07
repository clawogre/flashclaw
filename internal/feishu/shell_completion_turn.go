package feishu

import (
	"context"
	"errors"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/timers"
	"flashclaw/internal/tools"
)

func (b bot) registerShellCompletions(q *inbox) func() {
	if b.shellPost == nil {
		return func() {}
	}
	q.handleShell = b.shellCompletionTurn
	unregister, ok := timers.Register(q.ctx, b.history.shellCompletionSource(q.tryAdmitShellCompletion))
	if !ok {
		q.handleShell = nil
		return func() {}
	}
	return unregister
}

func (b bot) shellCompletionTurn(ctx context.Context, mapping sqlite.FeishuMapping) {
	ctx = conversation.WithFeishuShellCompletionHistory(turnContext{ctx})
	var err error
	if b.storage != nil {
		err = b.deliverScopedShellCompletion(ctx, mapping)
	} else {
		err = b.history.deliverShellCompletion(ctx, mapping, b.replyToShellCompletion)
	}
	if err != nil && ctx.Err() == nil {
		b.logger.Warn("Feishu shell completion delivery failed")
	}
}

func (b bot) replyToShellCompletion(ctx context.Context, mapping sqlite.FeishuMapping, event conversation.ShellCompletion) error {
	defer b.history.enter(mapping.Key)()
	return b.replyToClaimedShellCompletion(ctx, mapping, conversation.New(b.model, b.history.writer, mapping.Key), 0, event)
}

func (b bot) deliverScopedShellCompletion(ctx context.Context, mapping sqlite.FeishuMapping) error {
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

func (b bot) replyToClaimedShellCompletion(ctx context.Context, mapping sqlite.FeishuMapping, session *conversation.Session, id int64, event conversation.ShellCompletion) error {
	var silent bool
	modelCtx := tools.WithDoNothing(tools.WithShellCompletionOnly(ctx), func(string) { silent = true })
	// Preserve typed history replay without exposing image or file tools.
	images, _, err := b.scopedImages(ctx, mapping.Key, mapping.Scope, false)
	b.warnImageReplay(err)
	modelCtx = conversation.WithImageReplayOnly(conversation.WithImageStore(modelCtx, images))
	var reply string
	if id != 0 {
		reply, err = session.ReplyToClaimedShellCompletion(modelCtx, id, event)
	} else {
		reply, err = session.ReplyToShellCompletion(modelCtx, event)
	}
	if err != nil || silent {
		return err
	}

	content := richText(reply)
	if b.scoped != nil {
		if err := b.scoped.Authorize(ctx, feishuIdentity(mapping.Scope), mapping.Key); err != nil {
			return err
		}
	} else {
		if _, err := b.history.writer.BindFeishuShellRecovery(ctx, mapping.Key, mapping.Scope, b.history.authorizeShellScope); err != nil {
			return err
		}
		if !b.history.authorizeShellScope(ctx, mapping.Scope) {
			return errors.New("shell completion delivery is no longer authorized")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Job IDs are durable and unique in the store. Keep their send keys
	// independent of inbound message IDs and timer turn IDs.
	return b.shellPost(ctx, mapping.Scope.ChatID, "shell_completion\x00"+event.ID, content)
}
