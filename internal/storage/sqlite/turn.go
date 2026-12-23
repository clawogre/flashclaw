package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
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
	ErasedAt                    *int64
	Result                      *string
	ImageIDs                    []string
}

// HistoryResult renders an unknown outcome without implying the tool can be retried.
func (c Call) HistoryResult() string {
	return (conversation.RecordedToolCall{Result: c.Result, Erased: c.ErasedAt != nil}).HistoryResult()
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
	err := s.write(ctx, func(q *db.Queries) error {
		var err error
		id, err = startTurn(ctx, q, scope.id, excluded, now)
		if err != nil {
			return err
		}
		return appendInput(ctx, q, scope.id, id, "user", input)
	})
	if err != nil {
		return 0, fmt.Errorf("start turn: %w", err)
	}
	return id, nil
}

func startTurn(ctx context.Context, q *db.Queries, conversationID int64, excluded bool, now time.Time) (int64, error) {
	return q.StartTurn(ctx, db.StartTurnParams{
		ConversationID: conversationID, MemoryExcluded: sqliteBool(excluded), StartedAt: now.UnixMilli(),
	})
}

func (s *Store) AppendInput(ctx context.Context, scope Scope, id int64, input Input) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(q *db.Queries) error {
		return appendInput(ctx, q, scope.id, id, "user", input)
	})
}

func appendInput(ctx context.Context, q *db.Queries, conversationID, id int64, source string, input Input) error {
	seq, err := nextStep(ctx, q, conversationID, id)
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
	images, err := encodeImages(ctx, q, conversationID, input.ImageIDs)
	if err != nil {
		return err
	}
	return q.AppendInput(ctx, db.AppendInputParams{
		TurnID: id, Seq: seq, InputSource: sql.NullString{String: source, Valid: true},
		Body: input.Body, InputMetadata: nullString(metadata), ImageIds: images,
	})
}

func nextStep(ctx context.Context, q *db.Queries, conversationID, id int64) (int64, error) {
	value, err := q.NextStep(ctx, db.NextStepParams{TurnID: id, ConversationID: conversationID})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	// SQLite promotes overflowing integer arithmetic to REAL. Keep the
	// integer scan so an overflowing step sequence still fails.
	var seq sql.NullInt64
	if err := seq.Scan(value); err != nil {
		return 0, fmt.Errorf("read next step sequence: %w", err)
	}
	return seq.Int64, nil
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
	err := s.write(ctx, func(q *db.Queries) error {
		var err error
		seq, err = nextStep(ctx, q, scope.id, id)
		if err != nil {
			return err
		}
		if err := q.AppendToolRound(ctx, db.AppendToolRoundParams{TurnID: id, Seq: seq, Body: body}); err != nil {
			return err
		}
		for position, call := range calls {
			if err := q.InsertToolCall(ctx, db.InsertToolCallParams{
				TurnID: id, StepSeq: seq, Position: int64(position), ProviderCallID: call.ProviderID,
				ToolName: call.Name, Arguments: call.Arguments,
			}); err != nil {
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
	return s.write(ctx, func(q *db.Queries) error {
		images, err := encodeImages(ctx, q, scope.id, imageIDs)
		if err != nil {
			return err
		}
		return changed(q.RecordToolResult(ctx, db.RecordToolResultParams{
			Result: sql.NullString{String: result, Valid: true}, ImageIds: images, TurnID: id,
			StepSeq: seq, Position: position, ConversationID: scope.id,
		}))
	})
}

func (s *Store) FinishTurn(ctx context.Context, scope Scope, id int64, state string, final *string, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	if state != "answered" && state != "silent" && state != "unfinished" {
		return errors.New("invalid terminal turn state")
	}
	return s.write(ctx, func(q *db.Queries) error {
		return finishTurn(ctx, q, scope.id, id, state, final, now)
	})
}

func finishTurn(ctx context.Context, q *db.Queries, conversationID, id int64, state string, final *string, now time.Time) error {
	if err := changed(q.FinishTurn(ctx, db.FinishTurnParams{
		State: state, FinalText: nullString(final), EndedAt: sql.NullInt64{Int64: now.UnixMilli(), Valid: true},
		TurnID: id, ConversationID: conversationID,
	})); err != nil {
		return err
	}
	return changed(q.AdvanceStable(ctx, db.AdvanceStableParams{TurnID: id, ConversationID: conversationID}))
}

func (s *Store) Recover(ctx context.Context, scope Scope, now time.Time) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return s.write(ctx, func(q *db.Queries) error {
		if _, err := finishRunning(ctx, q, scope.id, now); err != nil {
			return err
		}
		return q.InterruptRunningJobs(ctx, scope.id)
	})
}

// finishRunning returns zero when there was no running turn to finish.
func finishRunning(ctx context.Context, q *db.Queries, conversationID int64, now time.Time) (int64, error) {
	id, err := q.GetRunningTurnID(ctx, conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if err := finishTurn(ctx, q, conversationID, id, "unfinished", nil, now); err != nil {
		return 0, err
	}
	return id, nil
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
	tx, err := s.reader.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin history snapshot: %w", err)
	}
	defer tx.Rollback()
	q := s.readQueries.WithTx(tx)
	args := db.ListHistoryParams{ConversationID: scope.id, AfterID: after, ThroughID: through, PageSize: int64(limit)}
	var rows []db.Turn
	if newest {
		rows, err = q.ListRecentHistory(ctx, db.ListRecentHistoryParams(args))
	} else {
		rows, err = q.ListHistory(ctx, args)
	}
	if err != nil {
		return nil, fmt.Errorf("read conversation history: %w", err)
	}
	var out []Turn
	for _, row := range rows {
		steps, err := readSteps(ctx, q, scope.id, row.ID)
		if err != nil {
			return nil, fmt.Errorf("read conversation history: %w", err)
		}
		out = append(out, Turn{
			ID: row.ID, State: row.State, FinalText: stringPointer(row.FinalText), MemoryExcluded: row.MemoryExcluded != 0,
			StartedAt: row.StartedAt, EndedAt: int64Pointer(row.EndedAt), Steps: steps,
		})
	}
	return out, nil
}

func readSteps(ctx context.Context, q *db.Queries, conversationID, id int64) ([]Step, error) {
	rows, err := q.ListTurnSteps(ctx, id)
	if err != nil {
		return nil, err
	}
	var steps []Step
	for _, row := range rows {
		step := Step{Sequence: row.Seq, Kind: row.Kind, Source: row.InputSource, Body: row.Body}
		if row.InputMetadata.Valid {
			step.Metadata = json.RawMessage(row.InputMetadata.String)
		}
		if err := json.Unmarshal([]byte(row.ImageIds), &step.ImageIDs); err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	for i := range steps {
		step := &steps[i]
		if err := checkImages(ctx, q, conversationID, step.ImageIDs); err != nil {
			return nil, err
		}
		if step.Kind == "tool_round" {
			step.Calls, err = readCalls(ctx, q, conversationID, id, step.Sequence)
			if err != nil {
				return nil, err
			}
		}
	}
	return steps, nil
}

func readCalls(ctx context.Context, q *db.Queries, conversationID, id, seq int64) ([]Call, error) {
	rows, err := q.ListToolCalls(ctx, db.ListToolCallsParams{TurnID: id, StepSeq: seq})
	if err != nil {
		return nil, err
	}
	var calls []Call
	for _, row := range rows {
		call := Call{ProviderID: row.ProviderCallID, Name: row.ToolName, Arguments: row.Arguments, Result: stringPointer(row.Result), ErasedAt: int64Pointer(row.ErasedAt)}
		if err := json.Unmarshal([]byte(row.ImageIds), &call.ImageIDs); err != nil {
			return nil, err
		}
		calls = append(calls, call)
	}
	for _, call := range calls {
		if err := checkImages(ctx, q, conversationID, call.ImageIDs); err != nil {
			return nil, err
		}
	}
	return calls, nil
}
