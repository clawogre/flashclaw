package single

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// GroupDisplayName is used by the existing Telegram trace label cache.
func (c *Channels) GroupDisplayName(ctx context.Context, key Identity, authorize Authorize) (string, error) {
	if key.ChatKind != "group" || authorize == nil {
		return "", ErrNotFound
	}
	if err := authorize(ctx, key); err != nil {
		return "", err
	}
	var name string
	err := c.store.db.QueryRowContext(ctx, `SELECT coalesce(display_name,'') FROM channel_chats
		WHERE channel=? AND connector_key=? AND principal_key=? AND chat_kind='group' AND external_chat_key=?`,
		key.Channel, key.Connector, key.Principal, key.Chat).Scan(&name)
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
	_, err := c.store.db.ExecContext(ctx, `INSERT INTO channel_chats
		(channel,connector_key,principal_key,chat_kind,external_chat_key,display_name)
		VALUES(?,?,?,'group',?,?) ON CONFLICT(channel,connector_key,principal_key,chat_kind,external_chat_key)
		DO UPDATE SET display_name=excluded.display_name`, key.Channel, key.Connector, key.Principal, key.Chat, name)
	return err
}

// PruneTelegramGroupTimers keeps the existing removal semantics for a
// verified connection. Other connections' rows are outside this operation.
func (c *Channels) PruneTelegramGroupTimers(ctx context.Context, connector, principal string, allowedChats []string) error {
	allowed, err := json.Marshal(allowedChats)
	if err != nil {
		return err
	}
	return c.store.write(ctx, func(tx *sql.Tx) error {
		const removed = `SELECT c.id FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
			WHERE h.channel='telegram' AND h.connector_key=? AND h.principal_key=? AND h.chat_kind='group'
			AND h.external_chat_key NOT IN (SELECT value FROM json_each(?))`
		for _, table := range []string{"ticker_events", "session_tickers"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE conversation_id IN ("+removed+")",
				connector, principal, string(allowed)); err != nil {
				return err
			}
		}
		return nil
	})
}
