package sqlite

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

// FeishuScope identifies a conversation after the caller authorizes its source.
type FeishuScope struct {
	AppID      string
	UserOpenID string
	ChatID     string
	ChatKind   string // "p2p" or "group"
}

var (
	feishuScopeAppID  = regexp.MustCompile(`^cli_[A-Za-z0-9]{1,64}$`)
	feishuScopeUserID = regexp.MustCompile(`^ou_[A-Za-z0-9]{1,64}$`)
	feishuScopeChatID = regexp.MustCompile(`^oc_[A-Za-z0-9]{1,64}$`)
)

func (scope FeishuScope) valid() bool {
	return feishuScopeAppID.MatchString(scope.AppID) && feishuScopeUserID.MatchString(scope.UserOpenID) &&
		feishuScopeChatID.MatchString(scope.ChatID) && (scope.ChatKind == "p2p" || scope.ChatKind == "group")
}

func isFeishuConversationKey(key conversation.Key) bool {
	return key.ChatID == 0 && key.ThreadID < 0
}

func isAllocatedFeishuKey(key conversation.Key) bool {
	return isFeishuConversationKey(key) && key.ThreadID >= -math.MaxInt32
}

// ResolveFeishuKey returns the storage key for an authorized scope in this database.
// Callers must authorize the source before resolution and use the key only with
// this database. The mapping is append-only.
func (s *Store) ResolveFeishuKey(ctx context.Context, scope FeishuScope) (conversation.Key, error) {
	if !scope.valid() {
		return conversation.Key{}, errors.New("invalid Feishu conversation scope")
	}
	params := db.InsertFeishuConversationKeyParams(scope)
	if err := s.q.InsertFeishuConversationKey(ctx, params); err != nil {
		return conversation.Key{}, fmt.Errorf("allocate Feishu conversation key: %w", err)
	}
	id, err := s.q.FindFeishuConversationKey(ctx, db.FindFeishuConversationKeyParams(params))
	if err != nil {
		return conversation.Key{}, fmt.Errorf("find Feishu conversation key: %w", err)
	}
	if id < 1 || id > math.MaxInt32 {
		return conversation.Key{}, errors.New("invalid Feishu conversation key ID")
	}
	return conversation.Key{ThreadID: -int(id)}, nil
}

// LoadFeishuScope reverses a key in this database. It performs no authorization.
func (s *Store) LoadFeishuScope(ctx context.Context, key conversation.Key) (FeishuScope, error) {
	if !isAllocatedFeishuKey(key) {
		return FeishuScope{}, errors.New("invalid Feishu conversation key")
	}
	row, err := s.q.LoadFeishuConversationKey(ctx, -int64(key.ThreadID))
	if err != nil {
		return FeishuScope{}, fmt.Errorf("load Feishu conversation scope: %w", err)
	}
	scope := FeishuScope(row)
	if !scope.valid() {
		return FeishuScope{}, errors.New("invalid stored Feishu conversation scope")
	}
	return scope, nil
}

// FeishuMapping identifies one existing history partition.
type FeishuMapping struct {
	Key   conversation.Key
	Scope FeishuScope
}

// Valid reports whether the mapping has a valid scope and key shape.
// The caller must still bind the mapping against the database before using it.
func (m FeishuMapping) Valid() bool {
	return m.Scope.valid() && isAllocatedFeishuKey(m.Key)
}

func (s *Store) ListFeishuMappings(ctx context.Context, app, account string, after int64, limit int) ([]FeishuMapping, error) {
	if limit <= 0 {
		return nil, errors.New("positive Feishu mapping page size required")
	}
	rows, err := s.q.ListFeishuMappings(ctx, db.ListFeishuMappingsParams{
		AppID: app, UserOpenID: account, AfterID: after, PageSize: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list Feishu mappings: %w", err)
	}
	mappings := make([]FeishuMapping, 0, len(rows))
	for _, row := range rows {
		mappings = append(mappings, FeishuMapping{
			Key:   conversation.Key{ThreadID: -int(row.ID)},
			Scope: FeishuScope{AppID: row.AppID, UserOpenID: row.UserOpenID, ChatID: row.ChatID, ChatKind: row.ChatKind},
		})
	}
	return mappings, nil
}

func (s *Store) feishuMemoryPosition(ctx context.Context, key conversation.Key) (string, int64, error) {
	row, err := s.q.LoadFeishuMemoryPosition(ctx, -int64(key.ThreadID))
	if err != nil {
		return "", 0, fmt.Errorf("load Feishu source position: %w", err)
	}
	if len(row.MemoryIdentity) != 64 {
		return "", 0, errors.New("invalid Feishu source identity")
	}
	if _, err := hex.DecodeString(row.MemoryIdentity); err != nil || strings.ToLower(row.MemoryIdentity) != row.MemoryIdentity {
		return "", 0, errors.New("invalid Feishu source identity")
	}
	return row.MemoryIdentity, row.MemoryCursor, nil
}
