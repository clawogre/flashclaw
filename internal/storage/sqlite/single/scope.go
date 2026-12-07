package single

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Identity contains normalized native keys from the channel boundary.
type Identity struct {
	Channel, Connector, Principal, ChatKind, Chat, Thread string
}

type Scope struct {
	store *Store
	id    int64
}

func (scope Scope) ID() int64 { return scope.id }

func (s *Store) check(scope Scope) error {
	if scope.store != s || scope.id <= 0 {
		return ErrNotFound
	}
	return nil
}

// Authorize checks a complete identity against current channel configuration.
// It runs before any lookup or transaction and must not use database rows as grants.
type Authorize func(context.Context, Identity) error

func (s *Store) Resolve(ctx context.Context, key Identity, displayName *string, authorize Authorize) (Scope, error) {
	return s.resolve(ctx, key, displayName, authorize, true)
}

func (s *Store) Lookup(ctx context.Context, key Identity, authorize Authorize) (Scope, error) {
	return s.resolve(ctx, key, nil, authorize, false)
}

func (s *Store) resolve(ctx context.Context, key Identity, displayName *string, authorize Authorize, create bool) (Scope, error) {
	if authorize == nil {
		return Scope{}, ErrNotFound
	}
	if key.Channel != "telegram" && key.Channel != "feishu" ||
		key.ChatKind != "group" && key.ChatKind != "private" ||
		key.Connector == "" || key.Principal == "" || key.Chat == "" || key.Thread == "" {
		return Scope{}, errors.New("invalid native conversation identity")
	}
	if err := authorize(ctx, key); err != nil {
		return Scope{}, fmt.Errorf("authorize conversation: %w", err)
	}
	args := []any{key.Channel, key.Connector, key.Principal, key.ChatKind, key.Chat}
	var id int64
	if !create {
		err := s.db.QueryRowContext(ctx, `SELECT c.id FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
			WHERE h.channel=? AND h.connector_key=? AND h.principal_key=? AND h.chat_kind=?
			AND h.external_chat_key=? AND c.external_thread_key=?`, append(args, key.Thread)...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return Scope{}, ErrNotFound
		}
		if err != nil {
			return Scope{}, fmt.Errorf("find authorized conversation: %w", err)
		}
		return Scope{store: s, id: id}, nil
	}
	if displayName != nil {
		name := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
				return -1
			}
			return r
		}, *displayName))
		displayName = nil
		if name != "" {
			displayName = &name
		}
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		var chatID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO channel_chats
			(channel,connector_key,principal_key,chat_kind,external_chat_key,display_name) VALUES(?,?,?,?,?,?)
			ON CONFLICT(channel,connector_key,principal_key,chat_kind,external_chat_key)
			DO UPDATE SET display_name=coalesce(excluded.display_name,channel_chats.display_name)
			RETURNING id`, append(args, displayName)...).Scan(&chatID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO conversations(chat_id,external_thread_key)
			VALUES(?,?) ON CONFLICT(chat_id,external_thread_key) DO NOTHING`, chatID, key.Thread); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, "SELECT id FROM conversations WHERE chat_id=? AND external_thread_key=?", chatID, key.Thread).Scan(&id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO context_epochs(conversation_id) VALUES(?)
			ON CONFLICT(conversation_id) WHERE closed_at IS NULL DO NOTHING`, id)
		return err
	})
	if err != nil {
		return Scope{}, fmt.Errorf("resolve authorized conversation: %w", err)
	}
	return Scope{store: s, id: id}, nil
}

type Settings struct {
	Model, Route *string
	Generation   int64
}

func (s *Store) Settings(ctx context.Context, scope Scope) (Settings, error) {
	var settings Settings
	if err := s.check(scope); err != nil {
		return settings, err
	}
	err := s.db.QueryRowContext(ctx, "SELECT model_ref,routing_session_id,generation FROM conversations WHERE id=?",
		scope.id).Scan(&settings.Model, &settings.Route, &settings.Generation)
	if err != nil {
		return Settings{}, fmt.Errorf("read conversation settings: %w", err)
	}
	return settings, nil
}

func (s *Store) SetModel(ctx context.Context, scope Scope, model *string) error {
	if err := s.check(scope); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "UPDATE conversations SET model_ref=? WHERE id=?", model, scope.id)
	return err
}

func (s *Store) SetRoute(ctx context.Context, scope Scope, generation int64, route *string) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, "UPDATE conversations SET routing_session_id=? WHERE id=? AND generation=?",
		route, scope.id, generation))
}

func changed(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

// AuthorizedPage reads a bounded page of candidate conversations for one
// connection and rechecks every candidate before exposing its internal scope.
// Advance using the returned cursor even if all candidates were denied.
func (s *Store) AuthorizedPage(ctx context.Context, channel, connector, principal string, after int64, limit int, authorize Authorize) ([]ScopedIdentity, int64, error) {
	if authorize == nil || after < 0 || limit < 1 || limit > 256 || connector == "" || principal == "" {
		return nil, after, errors.New("invalid authorized scope page")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,h.chat_kind,h.external_chat_key,c.external_thread_key
		FROM conversations c JOIN channel_chats h ON h.id=c.chat_id
		WHERE h.channel=? AND h.connector_key=? AND h.principal_key=? AND c.id>? ORDER BY c.id LIMIT ?`,
		channel, connector, principal, after, limit)
	if err != nil {
		return nil, after, fmt.Errorf("list candidate conversations: %w", err)
	}
	defer rows.Close()
	var candidates []ScopedIdentity
	cursor := after
	for rows.Next() {
		key := Identity{Channel: channel, Connector: connector, Principal: principal}
		if err := rows.Scan(&cursor, &key.ChatKind, &key.Chat, &key.Thread); err != nil {
			return nil, after, err
		}
		candidates = append(candidates, ScopedIdentity{Scope: Scope{store: s, id: cursor}, Identity: key})
	}
	if err := rows.Err(); err != nil {
		return nil, after, err
	}
	if err := rows.Close(); err != nil {
		return nil, after, err
	}
	var out []ScopedIdentity
	for _, candidate := range candidates {
		if err := authorize(ctx, candidate.Identity); err != nil {
			if !errors.Is(err, ErrNotFound) {
				return nil, after, fmt.Errorf("recheck conversation authorization: %w", err)
			}
			continue
		}
		out = append(out, candidate)
	}
	return out, cursor, nil
}

type ScopedIdentity struct {
	Scope    Scope
	Identity Identity
}

// ensureRoute returns the current route or initializes it atomically.
func (s *Store) ensureRoute(ctx context.Context, scope Scope, candidate string) (string, error) {
	if err := s.check(scope); err != nil {
		return "", err
	}
	var route string
	err := s.db.QueryRowContext(ctx, `UPDATE conversations SET routing_session_id=coalesce(routing_session_id,?)
		WHERE id=? RETURNING routing_session_id`, candidate, scope.id).Scan(&route)
	if err != nil {
		return "", fmt.Errorf("initialize conversation route: %w", err)
	}
	return route, nil
}
