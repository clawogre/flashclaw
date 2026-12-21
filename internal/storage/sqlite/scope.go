package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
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
	if !create {
		id, err := s.queries.FindConversation(ctx, db.FindConversationParams{
			Channel: key.Channel, ConnectorKey: key.Connector, PrincipalKey: key.Principal,
			ChatKind: key.ChatKind, ExternalChatKey: key.Chat, ExternalThreadKey: key.Thread,
		})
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
	var id int64
	err := s.write(ctx, func(q *db.Queries) error {
		chatID, err := q.UpsertChat(ctx, db.UpsertChatParams{
			Channel: key.Channel, ConnectorKey: key.Connector, PrincipalKey: key.Principal,
			ChatKind: key.ChatKind, ExternalChatKey: key.Chat, DisplayName: nullString(displayName),
		})
		if err != nil {
			return err
		}
		if err := q.InsertConversation(ctx, db.InsertConversationParams{ChatID: chatID, ExternalThreadKey: key.Thread}); err != nil {
			return err
		}
		id, err = q.FindConversationByThread(ctx, db.FindConversationByThreadParams{ChatID: chatID, ExternalThreadKey: key.Thread})
		if err != nil {
			return err
		}
		return q.EnsureActiveEpoch(ctx, id)
	})
	if err != nil {
		return Scope{}, fmt.Errorf("resolve authorized conversation: %w", err)
	}
	return Scope{store: s, id: id}, nil
}

type Settings struct {
	Effort     string
	Model      *string
	Generation int64
}

func (s *Store) Settings(ctx context.Context, scope Scope) (Settings, error) {
	if err := s.check(scope); err != nil {
		return Settings{}, err
	}
	row, err := s.queries.GetSettings(ctx, scope.id)
	if err != nil {
		return Settings{}, fmt.Errorf("read conversation settings: %w", err)
	}
	return Settings{Effort: row.ReasoningEffort, Model: stringPointer(row.ModelRef), Generation: row.Generation}, nil
}

func (s *Store) SetModel(ctx context.Context, scope Scope, model *string, effort string) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if model == nil || effort == "" {
		effort = "default"
	}
	var previous sql.NullString
	stage := "begin_transaction"
	err := s.write(ctx, func(q *db.Queries) error {
		stage = "read_previous"
		settings, err := q.GetSettings(ctx, scope.id)
		if err != nil {
			return err
		}
		previous = settings.ModelRef
		stage = "write_selection"
		if err := q.SetModel(ctx, db.SetModelParams{ReasoningEffort: effort, ModelRef: nullString(model), ConversationID: scope.id}); err != nil {
			return err
		}
		stage = "commit"
		return nil
	})
	fields := []zap.Field{zap.Int64("conversation_id", scope.id), zap.String("requested_model_ref", nullString(model).String), zap.String("reasoning_effort", effort)}
	if err != nil {
		outcome := "failed"
		if stage == "commit" {
			outcome = "commit_unconfirmed"
		}
		servicelog.Debug(ctx, "topic model selection", append(fields, zap.String("stage", stage), zap.String("outcome", outcome), zap.Error(err))...)
		return err
	}
	modelRef := nullString(model).String
	selectionMode := func(ref string) string {
		if ref == "" {
			return "follow_default"
		}
		return "fixed"
	}
	servicelog.Debug(ctx, "topic model selection", append(fields, zap.String("outcome", "committed"),
		zap.String("previous_model_ref", previous.String), zap.String("previous_selection_mode", selectionMode(previous.String)),
		zap.String("previous_effective_model_ref", conversation.DisplayModelRef(ctx, previous.String)),
		zap.String("selection_mode", selectionMode(modelRef)),
		zap.String("saved_model_ref", modelRef), zap.String("effective_model_ref", conversation.DisplayModelRef(ctx, modelRef)))...)
	return nil
}

// AuthorizedPage reads a bounded page of candidate conversations for one
// connection and rechecks every candidate before exposing its internal scope.
// Advance using the returned cursor even if all candidates were denied.
func (s *Store) AuthorizedPage(ctx context.Context, channel, connector, principal string, after int64, limit int, authorize Authorize) ([]ScopedIdentity, int64, error) {
	if authorize == nil || after < 0 || limit < 1 || limit > 256 || connector == "" || principal == "" {
		return nil, after, errors.New("invalid authorized scope page")
	}
	rows, err := s.queries.ListCandidateConversations(ctx, db.ListCandidateConversationsParams{
		Channel: channel, ConnectorKey: connector, PrincipalKey: principal, AfterID: after, PageSize: int64(limit),
	})
	if err != nil {
		return nil, after, fmt.Errorf("list candidate conversations: %w", err)
	}
	cursor := after
	if len(rows) != 0 {
		cursor = rows[len(rows)-1].ID
	}
	var out []ScopedIdentity
	for _, row := range rows {
		candidate := ScopedIdentity{
			Scope: Scope{store: s, id: row.ID},
			Identity: Identity{Channel: channel, Connector: connector, Principal: principal,
				ChatKind: row.ChatKind, Chat: row.ExternalChatKey, Thread: row.ExternalThreadKey},
		}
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

// sessionID reads valid IDs directly. Missing or invalid IDs are rechecked and
// replaced in an immediate write transaction.
func (s *Store) sessionID(ctx context.Context, scope Scope) (string, error) {
	if err := s.check(scope); err != nil {
		return "", err
	}
	current, err := s.readQueries.GetSessionID(ctx, scope.id)
	if err != nil {
		return "", fmt.Errorf("read conversation session ID: %w", err)
	}
	if current.Valid && generatedid.Valid(generatedid.Session, current.String) {
		return current.String, nil
	}

	var id string
	err = s.write(ctx, func(q *db.Queries) error {
		current, err := q.GetSessionID(ctx, scope.id)
		if err != nil {
			return err
		}
		if current.Valid && generatedid.Valid(generatedid.Session, current.String) {
			id = current.String
			return nil
		}
		id = generatedid.New(generatedid.Session)
		return q.SetSessionID(ctx, db.SetSessionIDParams{
			SessionID: nullString(&id), ConversationID: scope.id,
		})
	})
	if err != nil {
		return "", fmt.Errorf("get or create conversation session ID: %w", err)
	}
	return id, nil
}
