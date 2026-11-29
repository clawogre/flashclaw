package conversation

import "context"

type followUpKey struct{}

// WithFollowUpSource supplies pending user messages at model or tool boundaries.
// The source must not block waiting for new input. Calls are serial within a reply.
func WithFollowUpSource(ctx context.Context, take func() []string) context.Context {
	if take == nil {
		return ctx
	}
	return context.WithValue(ctx, followUpKey{}, take)
}

// TakeFollowUps returns newly available user messages in arrival order. Providers
// call it before new work and before accepting a generated answer, never to
// interrupt an in-flight request or tool.
func TakeFollowUps(ctx context.Context) []string {
	if ctx.Err() != nil {
		return nil
	}
	take, _ := ctx.Value(followUpKey{}).(func() []string)
	if take == nil {
		return nil
	}
	return take()
}
