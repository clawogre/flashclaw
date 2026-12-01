package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func (s *Store) TelegramGroupTraceName(ctx context.Context, chatID int64) (string, error) {
	name, err := s.q.TelegramGroupTraceName(ctx, chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load Telegram group trace name: %w", err)
	}
	return name, nil
}

func (s *Store) SaveTelegramGroupTraceName(ctx context.Context, chatID int64, name string) error {
	if err := s.q.SaveTelegramGroupTraceName(ctx, db.SaveTelegramGroupTraceNameParams{ChatID: chatID, Name: name}); err != nil {
		return fmt.Errorf("save Telegram group trace name: %w", err)
	}
	return nil
}
