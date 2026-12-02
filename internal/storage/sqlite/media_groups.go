package sqlite

import (
	"context"
	"errors"
	"fmt"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func (s *Store) SaveTelegramMediaGroup(ctx context.Context, key conversation.Key, group conversation.MediaGroup) error {
	if group.ID == "" || len(group.ID) > 128 || group.UserID <= 0 || len(group.Members) == 0 || len(group.Members) > 10 ||
		(group.Kind != "photo" && group.Kind != "document") {
		return errors.New("invalid Telegram media group")
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin media group: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	if err := q.InsertTelegramMediaGroup(ctx, db.InsertTelegramMediaGroupParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), GroupID: group.ID, UserID: group.UserID, Kind: group.Kind,
	}); err != nil {
		return fmt.Errorf("save media group: %w", err)
	}
	for i, member := range group.Members {
		if member.MessageID <= 0 || member.Reference == "" || (i != 0 && member.MessageID <= group.Members[i-1].MessageID) {
			return errors.New("invalid Telegram media group member")
		}
		if err := q.InsertTelegramMediaGroupMember(ctx, db.InsertTelegramMediaGroupMemberParams{
			ChatID: key.ChatID, ThreadID: int64(key.ThreadID), GroupID: group.ID, MessageID: int64(member.MessageID), Reference: member.Reference, MemberKind: member.Kind, Caption: member.Caption,
		}); err != nil {
			return fmt.Errorf("save media group member: %w", err)
		}
	}
	return tx.Commit()
}

func (s *Store) LoadTelegramMediaGroup(ctx context.Context, key conversation.Key, userID int64, groupID string, messageID int) (conversation.MediaGroup, error) {
	rows, err := s.q.ListTelegramMediaGroup(ctx, db.ListTelegramMediaGroupParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), UserID: userID, GroupID: groupID, MessageID: int64(messageID),
	})
	if err != nil {
		return conversation.MediaGroup{}, fmt.Errorf("load media group: %w", err)
	}
	if len(rows) == 0 {
		return conversation.MediaGroup{}, nil
	}
	group := conversation.MediaGroup{ID: rows[0].GroupID, Kind: rows[0].Kind, UserID: userID}
	for _, row := range rows {
		group.Members = append(group.Members, conversation.MediaGroupMember{MessageID: int(row.MessageID), Reference: row.Reference, Kind: row.MemberKind, Caption: row.Caption})
	}
	return group, nil
}
