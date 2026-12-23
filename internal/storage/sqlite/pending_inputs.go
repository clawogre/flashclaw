package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"flashclaw/internal/storage/sqlite/db"
)

// PendingInbox binds native intake and dispatch receipts to one authorized
// conversation. Stored payloads are transport data, not authorization; the
// receiver must validate recovered input again before dispatching it.
type PendingInbox struct {
	channels  *Channels
	identity  Identity
	authorize Authorize
}

func (c *Channels) PendingInbox(identity Identity, authorize Authorize) PendingInbox {
	return PendingInbox{c, identity, authorize}
}

type PendingInput struct {
	ID             int64
	NativeKey      string
	Payload        []byte
	IncognitoReset bool
}

// Save returns zero for a native key already waiting, dispatched or reset. No payload is
// returned across conversation boundaries, even for the same native key.
func (p PendingInbox) Save(ctx context.Context, key string, payload []byte) (int64, error) {
	if key == "" || len(payload) == 0 {
		return 0, errors.New("missing pending input identity or payload")
	}
	scope, err := p.channels.store.Resolve(ctx, p.identity, nil, p.authorize)
	if err != nil {
		return 0, err
	}
	id, err := p.channels.store.queries.SavePendingInput(ctx, db.SavePendingInputParams{ConversationID: scope.id, NativeKey: key, Payload: payload})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("save pending input: %w", err)
	}
	return id, nil
}

// SaveIncognitoReset makes the reset the first pending item. A redelivery
// must not clear newer receipts, so duplicate detection and the cut are atomic.
func (p PendingInbox) SaveIncognitoReset(ctx context.Context, key string, payload []byte) (int64, error) {
	if key == "" || len(payload) == 0 {
		return 0, errors.New("missing incognito reset identity or payload")
	}
	scope, err := p.channels.store.Resolve(ctx, p.identity, nil, p.authorize)
	if err != nil {
		return 0, err
	}
	var id int64
	err = p.channels.store.write(ctx, func(q *db.Queries) error {
		var err error
		id, err = q.SavePendingInput(ctx, db.SavePendingInputParams{ConversationID: scope.id, NativeKey: key, Payload: payload, IncognitoReset: 1})
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := q.ClearPendingInputsBefore(ctx, db.ClearPendingInputsBeforeParams{ConversationID: scope.id, BeforeID: id}); err != nil {
			return err
		}
		if err := q.ClearRestartRecovery(ctx, scope.id); err != nil {
			return err
		}
		return q.PruneDispatchedInputs(ctx, scope.id)
	})
	if err != nil {
		return 0, fmt.Errorf("save incognito reset: %w", err)
	}
	return id, nil
}

// Load returns pending receipts in admission order without claiming any of them.
func (p PendingInbox) Load(ctx context.Context) ([]PendingInput, error) {
	scope, err := p.channels.store.Lookup(ctx, p.identity, p.authorize)
	if err != nil {
		return nil, err
	}
	var result []PendingInput
	var after int64
	for {
		rows, err := p.channels.store.readQueries.ListPendingInputs(ctx, db.ListPendingInputsParams{ConversationID: scope.id, AfterID: after})
		if err != nil {
			return nil, fmt.Errorf("load pending inputs: %w", err)
		}
		if len(rows) == 0 {
			return result, nil
		}
		for _, row := range rows {
			result = append(result, PendingInput{ID: row.ID, NativeKey: row.NativeKey, Payload: row.Payload, IncognitoReset: row.IncognitoReset != 0})
			after = row.ID
		}
	}
}

// Acknowledge removes exactly one detached batch, never later arrivals. If
// reset cleared any receipt before handoff, roll back and do not dispatch.
func (p PendingInbox) Acknowledge(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	scope, err := p.channels.store.Lookup(ctx, p.identity, p.authorize)
	if err != nil {
		return err
	}
	return p.channels.store.write(ctx, func(q *db.Queries) error {
		for _, id := range ids {
			count, err := q.DispatchPendingInput(ctx, db.DispatchPendingInputParams{ConversationID: scope.id, ID: id})
			if err != nil {
				return fmt.Errorf("acknowledge pending input: %w", err)
			}
			if count != 1 {
				return ErrConflict
			}
		}
		return q.PruneDispatchedInputs(ctx, scope.id)
	})
}

// Clear is called at reset admission, before accepting new-generation input.
func (p PendingInbox) Clear(ctx context.Context) error {
	scope, err := p.channels.store.Lookup(ctx, p.identity, p.authorize)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Forget the bodies, but keep the same bounded native-key window as a
	// dispatched batch. A platform redelivery must not cross a reset.
	return p.channels.store.write(ctx, func(q *db.Queries) error {
		if err := q.ClearPendingInputs(ctx, scope.id); err != nil {
			return err
		}
		return q.PruneDispatchedInputs(ctx, scope.id)
	})
}

func (c *Channels) PendingInputScopes(ctx context.Context, connection Identity, authorize Authorize) ([]Identity, error) {
	if authorize == nil {
		return nil, ErrNotFound
	}
	var result []Identity
	var after int64
	for {
		rows, err := c.store.readQueries.ListPendingInputScopes(ctx, db.ListPendingInputScopesParams{Channel: connection.Channel, ConnectorKey: connection.Connector, PrincipalKey: connection.Principal, AfterID: after})
		if err != nil {
			return nil, fmt.Errorf("list pending inboxes: %w", err)
		}
		if len(rows) == 0 {
			return result, nil
		}
		for _, row := range rows {
			after = row.ID
			identity := connection
			identity.ChatKind, identity.Chat, identity.Thread = row.ChatKind, row.ExternalChatKey, row.ExternalThreadKey
			if err := authorize(ctx, identity); err == nil {
				result = append(result, identity)
			} else if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
	}
}
