package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

func (s *Store) SaveToolRound(ctx context.Context, key conversation.Key, turnID int64, text string, calls []conversation.ToolCall) (int64, error) {
	if len(calls) == 0 {
		return 0, errors.New("nonempty tool round required")
	}
	tx, err := s.conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tool round: %w", err)
	}
	defer tx.Rollback()
	q := s.q.WithTx(tx)
	id, err := q.InsertToolRound(ctx, db.InsertToolRoundParams{
		TurnID: turnID, ChatID: key.ChatID, ThreadID: int64(key.ThreadID), ToolText: text,
	})
	if err != nil {
		return 0, fmt.Errorf("insert tool round: %w", err)
	}
	for i, call := range calls {
		if err := q.InsertToolCall(ctx, db.InsertToolCallParams{
			RoundID: id, Position: int64(i), CallID: call.ID, Name: call.Name, Arguments: call.Arguments,
		}); err != nil {
			return 0, fmt.Errorf("insert tool call: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit tool round: %w", err)
	}
	return id, nil
}

func (s *Store) SaveToolResult(ctx context.Context, key conversation.Key, turnID, roundID int64, position int, output string) error {
	n, err := s.q.SetToolResult(ctx, db.SetToolResultParams{
		TurnID: turnID, ChatID: key.ChatID, ThreadID: int64(key.ThreadID), RoundID: roundID,
		Position: int64(position), Result: sql.NullString{String: output, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("set tool result: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("set tool result: expected 1 affected row, got %d", n)
	}
	return nil
}

func attachToolRounds(ctx context.Context, q *db.Queries, key conversation.Key, turns []conversation.StoredTurn) error {
	if len(turns) == 0 {
		return nil
	}
	first, last := turns[0].ID, turns[len(turns)-1].ID
	rows, err := q.ListToolCalls(ctx, db.ListToolCallsParams{
		FirstID: min(first, last), LastID: max(first, last), ChatID: key.ChatID, ThreadID: int64(key.ThreadID),
	})
	if err != nil {
		return fmt.Errorf("list tool calls: %w", err)
	}
	if len(rows) == 0 {
		return nil
	}
	byID := make(map[int64]*conversation.StoredTurn, len(turns))
	for i := range turns {
		byID[turns[i].ID] = &turns[i]
	}
	var round *conversation.StoredToolRound
	var roundID int64
	for _, row := range rows {
		if round == nil || roundID != row.RoundID {
			turn := byID[row.TurnID]
			if turn == nil || row.InputBytes < 0 || (row.InputBytes == 0 && len(turn.ImageIDs) == 0) || row.InputBytes > int64(len(turn.User)) {
				return errors.New("invalid tool round input boundary")
			}
			offset := int(row.InputBytes)
			// Input appended after a round starts with the separator and has
			// at least one byte of text. Validate this before replay slices it.
			const separator = "\n\n"
			if rest := turn.User[offset:]; offset != 0 && rest != "" && (len(rest) <= len(separator) || !strings.HasPrefix(rest, separator)) {
				return errors.New("invalid tool round input boundary")
			}
			if n := len(turn.ToolRounds); n > 0 {
				previous := turn.ToolRounds[n-1].InputBytes
				if previous != 0 && offset != previous && offset-previous <= len(separator) {
					return errors.New("invalid tool round input order")
				}
			}
			turn.ToolRounds = append(turn.ToolRounds, conversation.StoredToolRound{InputBytes: offset, Text: row.AssistantText})
			round = &turn.ToolRounds[len(turn.ToolRounds)-1]
			roundID = row.RoundID
		}
		call := conversation.RecordedToolCall{ToolCall: conversation.ToolCall{ID: row.CallID, Name: row.Name, Arguments: row.Arguments}}
		if row.Result.Valid {
			call.Result = &row.Result.String
		}
		round.Calls = append(round.Calls, call)
	}
	return nil
}
