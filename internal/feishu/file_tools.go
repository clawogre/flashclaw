package feishu

import (
	"context"

	"flashclaw/internal/conversation"
	"flashclaw/internal/tools"
)

func (b bot) withFileTools(ctx context.Context, key conversation.Key, scope feishuScope) context.Context {
	return tools.WithFeishuFileTools(ctx, b.registry, func(ctx context.Context) bool {
		return b.matchesAuthorizedScope(ctx, key, scope)
	})
}

func (b bot) matchesAuthorizedScope(ctx context.Context, key conversation.Key, scope feishuScope) bool {
	return b.scoped.Authorize(ctx, feishuIdentity(scope), key) == nil
}
