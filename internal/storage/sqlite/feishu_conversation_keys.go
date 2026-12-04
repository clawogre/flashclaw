package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"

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
	if !isFeishuConversationKey(key) || key.ThreadID < -math.MaxInt32 {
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
