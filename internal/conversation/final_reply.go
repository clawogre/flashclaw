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

type finalReplyFilterKey struct{}

// WithFinalReplyFilter lets a transport prepare completed assistant text before
// Session saves it. The filter may stage metadata in memory and must leave
// file access and delivery to the transport after persistence.
func WithFinalReplyFilter(ctx context.Context, filter func(string) string) context.Context {
	return context.WithValue(ctx, finalReplyFilterKey{}, filter)
}

// FilterFinalReply is called by providers only for the accepted final
// assistant text, after checking for newer input and terminal tool calls.
func FilterFinalReply(ctx context.Context, text string) string {
	if filter, _ := ctx.Value(finalReplyFilterKey{}).(func(string) string); filter != nil {
		return filter(text)
	}
	return text
}

type silentCompletionKey struct{}

// WithSilentCompletion lets a transport indicate that a terminal tool finished the turn.
func WithSilentCompletion(ctx context.Context, completed func() bool) context.Context {
	return context.WithValue(ctx, silentCompletionKey{}, completed)
}
