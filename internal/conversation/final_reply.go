package conversation

import (
	"context"
	"strings"
)

type preserveReplyWhitespaceKey struct{}

// WithPreservedReplyWhitespace keeps whitespace significant to the transport.
func WithPreservedReplyWhitespace(ctx context.Context) context.Context {
	return context.WithValue(ctx, preserveReplyWhitespaceKey{}, true)
}

// NormalizeReplyWhitespace applies the transport's final-reply whitespace policy.
func NormalizeReplyWhitespace(ctx context.Context, text string) string {
	if preserve, _ := ctx.Value(preserveReplyWhitespaceKey{}).(bool); preserve {
		return text
	}
	return strings.TrimSpace(text)
}

type finalReplyPartsFilterKey struct{}

// WithFinalReplyPartsFilter lets the channel clean the visible non-final text
// without allowing it to authorize attachment staging. An empty final string
// indicates the provider did not validate a final assistant segment.
func WithFinalReplyPartsFilter(ctx context.Context, filter func(prefix, final string) string) context.Context {
	return context.WithValue(ctx, finalReplyPartsFilterKey{}, filter)
}

// FilterFinalReply is called by providers only for accepted final assistant text.
func FilterFinalReply(ctx context.Context, text string) string {
	return FilterFinalReplyParts(ctx, "", text)
}

// FilterFinalReplyParts preserves the boundary between visible preliminary
// text and the accepted final assistant text.
func FilterFinalReplyParts(ctx context.Context, prefix, final string) string {
	if filter, _ := ctx.Value(finalReplyPartsFilterKey{}).(func(string, string) string); filter != nil {
		return filter(prefix, final)
	}
	return prefix + final
}

type silentCompletionKey struct{}

// WithSilentCompletion lets a transport indicate that a terminal tool finished the turn.
func WithSilentCompletion(ctx context.Context, completed func() bool) context.Context {
	return context.WithValue(ctx, silentCompletionKey{}, completed)
}
