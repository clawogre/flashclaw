package single

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"flashclaw/internal/storage/sqlite/single/db"
)

// GroupDisplayName is used by the existing Telegram trace label cache.
func (c *Channels) GroupDisplayName(ctx context.Context, key Identity, authorize Authorize) (string, error) {
	if key.ChatKind != "group" || authorize == nil {
		return "", ErrNotFound
	}
	if err := authorize(ctx, key); err != nil {
		return "", err
	}
	name, err := c.store.queries.GetGroupDisplayName(ctx, db.GetGroupDisplayNameParams{
		Channel: key.Channel, ConnectorKey: key.Connector, PrincipalKey: key.Principal, ExternalChatKey: key.Chat,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func (c *Channels) SaveGroupDisplayName(ctx context.Context, key Identity, name string, authorize Authorize) error {
	if key.ChatKind != "group" || authorize == nil {
		return ErrNotFound
	}
	if err := authorize(ctx, key); err != nil {
		return err
	}
	return c.store.queries.SaveGroupDisplayName(ctx, db.SaveGroupDisplayNameParams{
		Channel: key.Channel, ConnectorKey: key.Connector, PrincipalKey: key.Principal, ExternalChatKey: key.Chat,
		DisplayName: sql.NullString{String: name, Valid: true},
	})
}

// PruneTelegramGroupTimers keeps the existing removal semantics for a
// verified connection. Other connections' rows are outside this operation.
func (c *Channels) PruneTelegramGroupTimers(ctx context.Context, connector, principal string, allowedChats []string) error {
	allowed, err := json.Marshal(allowedChats)
	if err != nil {
		return err
	}
	return c.store.write(ctx, func(q *db.Queries) error {
		args := db.PruneTelegramGroupTickerEventsParams{ConnectorKey: connector, PrincipalKey: principal, AllowedChats: string(allowed)}
		if err := q.PruneTelegramGroupTickerEvents(ctx, args); err != nil {
			return err
		}
		return q.PruneTelegramGroupTickers(ctx, db.PruneTelegramGroupTickersParams(args))
	})
}
