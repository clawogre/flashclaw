package conversation

import "context"

type routingSessionKey struct{}

func (s *Session) withRoutingSession(ctx context.Context) context.Context {
	store, ok := s.store.(interface {
		RoutingSessionID(context.Context, Key) (string, error)
	})
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, routingSessionKey{}, func(ctx context.Context) (string, error) {
		return store.RoutingSessionID(ctx, s.key)
	})
}

// RoutingSessionID resolves the optional chat-scoped ID only when a model needs it.
func RoutingSessionID(ctx context.Context) string {
	if load, ok := ctx.Value(routingSessionKey{}).(func(context.Context) (string, error)); ok {
		if id, err := load(ctx); err == nil {
			return id
		}
	}
	return ""
}
