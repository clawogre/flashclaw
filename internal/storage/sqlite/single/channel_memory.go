package single

import (
	"cmp"
	"context"
	"slices"
)

type connectionGrant struct {
	connector, principal string
	authorize            Authorize
}

// SetWorkspaceMemory configures turn eligibility and discovery before starting
// either channel. A zero platform count disables collection.
func (c *Channels) SetWorkspaceMemory(platforms int) {
	c.memoryPlatforms = platforms
	c.excludeMemory = platforms == 0
	c.connections = make(map[string]connectionGrant, platforms)
	c.connectionReady = make(chan struct{}, 1)
}

// RegisterConnection publishes the same grant used by the ingress and scheduler.
// Telegram calls this after getMe, and Feishu calls it when its connection is ready.
func (c *Channels) RegisterConnection(channel, connector, principal string, authorize Authorize) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.memoryPlatforms == 0 {
		return
	}
	c.connections[channel] = connectionGrant{connector, principal, authorize}
	select {
	case c.connectionReady <- struct{}{}:
	default:
	}
}

func (c *Channels) WaitForConnections(ctx context.Context) error {
	for {
		c.mu.Lock()
		ready := len(c.connections) == c.memoryPlatforms
		c.mu.Unlock()
		if ready {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.connectionReady:
		}
	}
}

// WorkspaceScopes merges authorized pages by conversation ID. Stop at the
// earliest advanced cursor so a denser connection cannot hide another page.
func (c *Channels) WorkspaceScopes(ctx context.Context, after int64, limit int) ([]ScopedIdentity, int64, error) {
	c.mu.Lock()
	connections := make(map[string]connectionGrant, len(c.connections))
	for channel, grant := range c.connections {
		connections[channel] = grant
	}
	c.mu.Unlock()

	cursor := after
	var items []ScopedIdentity
	for channel, grant := range connections {
		page, next, err := c.store.AuthorizedPage(ctx, channel, grant.connector, grant.principal, after, limit, grant.authorize)
		if err != nil {
			return nil, after, err
		}
		if next > after && (cursor == after || next < cursor) {
			cursor = next
		}
		items = append(items, page...)
	}
	slices.SortFunc(items, func(a, b ScopedIdentity) int {
		return cmp.Compare(a.Scope.ID(), b.Scope.ID())
	})
	if len(items) > limit {
		cursor = min(cursor, items[limit-1].Scope.ID())
	}
	end := 0
	for end < len(items) && items[end].Scope.ID() <= cursor {
		if err := c.recover(ctx, items[end].Scope); err != nil {
			return nil, after, err
		}
		end++
	}
	return items[:end], cursor, nil
}
