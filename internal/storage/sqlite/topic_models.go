package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

func (s *Store) TopicModel(ctx context.Context, key conversation.Key) (string, error) {
	var ref string
	err := s.conn.QueryRowContext(ctx,
		"SELECT model_ref FROM topic_models WHERE chat_id = ? AND thread_id = ?", key.ChatID, key.ThreadID).Scan(&ref)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("load topic model: %w", err)
	}
	return ref, nil
}

func (s *Store) SetTopicModel(ctx context.Context, key conversation.Key, ref string) error {
	var err error
	if ref == "" {
		_, err = s.conn.ExecContext(ctx, "DELETE FROM topic_models WHERE chat_id = ? AND thread_id = ?", key.ChatID, key.ThreadID)
	} else {
		_, err = s.conn.ExecContext(ctx, `INSERT INTO topic_models (chat_id, thread_id, model_ref) VALUES (?, ?, ?)
ON CONFLICT (chat_id, thread_id) DO UPDATE SET model_ref = excluded.model_ref`, key.ChatID, key.ThreadID, ref)
	}
	if err != nil {
		return fmt.Errorf("save topic model: %w", err)
	}
	return nil
}
