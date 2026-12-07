package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/tools"
)

func (b bot) withFileTools(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) context.Context {
	return tools.WithFeishuFileTools(ctx, b.registry, func(ctx context.Context) bool {
		return b.matchesAuthorizedScope(ctx, key, scope)
	})
}

func (b bot) matchesAuthorizedScope(ctx context.Context, key conversation.Key, scope sqlite.FeishuScope) bool {
	if b.scoped != nil {
		return b.scoped.Authorize(ctx, feishuIdentity(scope), key) == nil
	}
	if !b.history.authorize(ctx, scope) {
		return false
	}
	current, err := b.history.writer.LoadFeishuScope(ctx, key)
	return err == nil && current == scope
}
