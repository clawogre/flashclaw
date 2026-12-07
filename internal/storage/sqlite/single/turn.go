package single

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"flashclaw/internal/conversation"
)

const maxImageRefs = 32
const maxInputMetadata = 64 << 10

type Input struct {
	Body     string
	Metadata json.RawMessage
	ImageIDs []string
}

type Call struct {
	ProviderID, Name, Arguments string
	Result                      *string
	ImageIDs                    []string
}

// HistoryResult renders an unknown outcome without implying the tool can be retried.
func (c Call) HistoryResult() string {
	return (conversation.RecordedToolCall{Result: c.Result}).HistoryResult()
}

type Step struct {
	Sequence           int64
	Kind, Source, Body string
	Metadata           json.RawMessage
	ImageIDs           []string
	Calls              []Call
}

type Turn struct {
	ID             int64
	State          string
	FinalText      *string
	MemoryExcluded bool
	StartedAt      int64
	EndedAt        *int64
	Steps          []Step
}

func (s *Store) StartTurn(ctx context.Context, scope Scope, input Input, excluded bool, now time.Time) (int64, error) {
	if err := s.check(scope); err != nil {
		return 0, err
	}
	var id int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = startTurn(ctx, tx, scope.id, excluded, now)
		if err != nil {
			return err
		}
		return appendInput(ctx, tx, scope.id, id, "user", input)
	})
	if err != nil {
		return 0, fmt.Errorf("start turn: %w", err)
	}
	return id, nil
}

func startTurn(ctx context.Context, tx *sql.Tx, conversationID int64, excluded bool, now time.Time) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `INSERT INTO turns(conversation_id,state,memory_excluded,started_at)
		VALUES(?,'running',?,?) RETURNING id`, conversationID, excluded, now.UnixMilli()).Scan(&id)
	return id, err
}

func (s *Store) AppendInput(ctx context.Context, scope Scope, id int64, input Input) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return appendInput(ctx, tx, scope.id, id, "user", input)
	})
}

func appendInput(ctx context.Context, tx *sql.Tx, conversationID, id int64, source string, input Input) error {
	seq, err := nextStep(ctx, tx, conversationID, id)
	if err != nil {
		return err
	}
	var metadata *string
	if len(input.Metadata) != 0 {
		if len(input.Metadata) > maxInputMetadata || !jsonObject(string(input.Metadata)) {
			return errors.New("invalid input metadata object")
		}
		value := string(input.Metadata)
		metadata = &value
	}
	images, err := encodeImages(ctx, tx, conversationID, input.ImageIDs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO turn_steps(turn_id,seq,kind,input_source,body,input_metadata,image_ids)
		VALUES(?,?,'input',?,?,?,?)`, id, seq, source, input.Body, metadata, images)
	return err
}

func nextStep(ctx context.Context, tx *sql.Tx, conversationID, id int64) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT max(seq)+1 FROM turn_steps WHERE turn_id=t.id),0)
		FROM turns t WHERE t.id=? AND t.conversation_id=? AND t.state='running'`, id, conversationID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return seq, err
}

func jsonObject(value string) bool {
	return strings.HasPrefix(strings.TrimSpace(value), "{") && json.Valid([]byte(value))
}

func (s *Store) AppendToolRound(ctx context.Context, scope Scope, id int64, body string, calls []Call) (int64, error) {
	if err := s.check(scope); err != nil {
		return 0, err
	}
	if len(calls) == 0 {
		return 0, errors.New("empty tool batch")
	}
	for _, call := range calls {
		if call.Name == "" || !jsonObject(call.Arguments) || call.Result != nil || len(call.ImageIDs) != 0 {
			return 0, errors.New("invalid undispatched tool call")
		}
	}
	var seq int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		seq, err = nextStep(ctx, tx, scope.id, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO turn_steps(turn_id,seq,kind,body)
			VALUES(?,?,'tool_round',?)`, id, seq, body); err != nil {
			return err
		}
		for position, call := range calls {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tool_calls(turn_id,step_seq,position,provider_call_id,tool_name,arguments)
				VALUES(?,?,?,?,?,?)`, id, seq, position, call.ProviderID, call.Name, call.Arguments); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("append tool batch: %w", err)
	}
	return seq, nil
}

func (s *Store) RecordToolResult(ctx context.Context, scope Scope, id, seq, position int64, result string, imageIDs []string) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		images, err := encodeImages(ctx, tx, scope.id, imageIDs)
		if err != nil {
			return err
		}
		return changed(tx.ExecContext(ctx, `UPDATE tool_calls SET result=?,image_ids=?
			WHERE turn_id=? AND step_seq=? AND position=? AND result IS NULL AND EXISTS
			(SELECT 1 FROM turns WHERE id=? AND conversation_id=? AND state='running')`,
			result, images, id, seq, position, id, scope.id))
	})
}

func (s *Store) FinishTurn(ctx context.Context, scope Scope, id int64, state string, final *string, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if state != "answered" && state != "silent" && state != "unfinished" {
		return errors.New("invalid terminal turn state")
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		return finishTurn(ctx, tx, scope.id, id, state, final, now)
	})
}

func finishTurn(ctx context.Context, tx *sql.Tx, conversationID, id int64, state string, final *string, now time.Time) error {
	if err := changed(tx.ExecContext(ctx, `UPDATE turns SET state=?,final_text=?,ended_at=?
		WHERE id=? AND conversation_id=? AND state='running'`, state, final, now.UnixMilli(), id, conversationID)); err != nil {
		return err
	}
	return changed(tx.ExecContext(ctx, `UPDATE context_epochs SET stable_through_turn_id=?
		WHERE conversation_id=? AND closed_at IS NULL AND stable_through_turn_id < ?`, id, conversationID, id))
}

func (s *Store) Recover(ctx context.Context, scope Scope, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := finishRunning(ctx, tx, scope.id, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE shell_jobs SET state='interrupted_by_restart'
			WHERE conversation_id=? AND state='running'`, scope.id)
		return err
	})
}

func finishRunning(ctx context.Context, tx *sql.Tx, conversationID int64, now time.Time) error {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM turns WHERE conversation_id=? AND state='running'`, conversationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return finishTurn(ctx, tx, conversationID, id, "unfinished", nil, now)
}

// History reads an ascending, inclusive-through page after the cursor.
// Missing image references fail the page. File availability is checked by the media loader.
func (s *Store) History(ctx context.Context, scope Scope, after, through int64, limit int) ([]Turn, error) {
	return s.history(ctx, scope, after, through, limit, false)
}

func (s *Store) history(ctx context.Context, scope Scope, after, through int64, limit int, newest bool) ([]Turn, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if after < 0 || through < after || limit < 1 || limit > 256 {
		return nil, errors.New("invalid history bounds")
	}
	var out []Turn
	tx, err := s.reader.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin history snapshot: %w", err)
	}
	defer tx.Rollback()
	err = func() error {
		order := "ASC"
		if newest {
			order = "DESC"
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,state,final_text,memory_excluded,started_at,ended_at
			FROM turns WHERE conversation_id=? AND id>? AND id<=? ORDER BY id `+order+" LIMIT ?", scope.id, after, through, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var turn Turn
			if err := rows.Scan(&turn.ID, &turn.State, &turn.FinalText, &turn.MemoryExcluded, &turn.StartedAt, &turn.EndedAt); err != nil {
				return err
			}
			out = append(out, turn)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for i := range out {
			out[i].Steps, err = readSteps(ctx, tx, scope.id, out[i].ID)
			if err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		return nil, fmt.Errorf("read conversation history: %w", err)
	}
	return out, nil
}

func readSteps(ctx context.Context, tx *sql.Tx, conversationID, id int64) ([]Step, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,kind,coalesce(input_source,''),body,input_metadata,image_ids
		FROM turn_steps WHERE turn_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var steps []Step
	for rows.Next() {
		var step Step
		var metadata *string
		var images string
		if err := rows.Scan(&step.Sequence, &step.Kind, &step.Source, &step.Body, &metadata, &images); err != nil {
			return nil, err
		}
		if metadata != nil {
			step.Metadata = json.RawMessage(*metadata)
		}
		if err := json.Unmarshal([]byte(images), &step.ImageIDs); err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range steps {
		step := &steps[i]
		if err := checkImages(ctx, tx, conversationID, step.ImageIDs); err != nil {
			return nil, err
		}
		if step.Kind == "tool_round" {
			step.Calls, err = readCalls(ctx, tx, conversationID, id, step.Sequence)
			if err != nil {
				return nil, err
			}
		}
	}
	return steps, nil
}

func readCalls(ctx context.Context, tx *sql.Tx, conversationID, id, seq int64) ([]Call, error) {
	rows, err := tx.QueryContext(ctx, `SELECT provider_call_id,tool_name,arguments,result,image_ids
		FROM tool_calls WHERE turn_id=? AND step_seq=? ORDER BY position`, id, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var calls []Call
	for rows.Next() {
		var call Call
		var images string
		if err := rows.Scan(&call.ProviderID, &call.Name, &call.Arguments, &call.Result, &images); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(images), &call.ImageIDs); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, call := range calls {
		if err := checkImages(ctx, tx, conversationID, call.ImageIDs); err != nil {
			return nil, err
		}
	}
	return calls, nil
}
