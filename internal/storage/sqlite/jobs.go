package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite/db"
)

func (s *Store) StartJob(ctx context.Context, scope Scope, generation int64, id, name string) error {
	return s.startJob(ctx, scope, generation, id, name, 0)
}

func (s *Store) startJob(ctx context.Context, scope Scope, generation int64, id, name string, originTurnID int64) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return changed(s.queries.StartJob(ctx, db.StartJobParams{
		JobID: id, Name: name, ConversationID: scope.id, Generation: generation, OriginTurnID: originTurnID,
	}))
}

func (s *Store) ReadJob(ctx context.Context, scope Scope, id string) (conversation.ShellJob, error) {
	return s.readJob(ctx, scope, nil, id)
}

func (s *Store) readJob(ctx context.Context, scope Scope, generation *int64, id string) (conversation.ShellJob, error) {
	if err := s.check(scope); err != nil {
		return conversation.ShellJob{}, err
	}
	row, err := s.queries.GetJob(ctx, db.GetJobParams{ConversationID: scope.id, JobID: id, Generation: nullInt64(generation)})
	if errors.Is(err, sql.ErrNoRows) {
		return conversation.ShellJob{}, conversation.ErrShellJobNotFound
	}
	if err != nil {
		return conversation.ShellJob{}, fmt.Errorf("read shell job: %w", err)
	}
	return conversation.ShellJob{
		ID: row.JobID, Name: row.Name, State: conversation.ShellJobState(row.State), ExitCode: row.ExitCode,
		Stdout: string(row.Stdout), Stderr: string(row.Stderr), Truncated: row.Truncated != 0,
	}, nil
}

func validateShellJobOutput(stdout, stderr string) error {
	if len(stdout) > conversation.MaxShellOutputBytes || len(stderr) > conversation.MaxShellOutputBytes {
		return errors.New("shell job output exceeds per-stream byte limit")
	}
	return nil
}

func (s *Store) FinishJob(ctx context.Context, scope Scope, generation int64, job conversation.ShellJob) error {
	if err := s.check(scope); err != nil {
		return err
	}
	switch job.State {
	case conversation.ShellExited:
		if job.ExitCode == nil {
			return errors.New("observed shell exit status required")
		}
	case conversation.ShellLaunchFailed, conversation.ShellWaitFailed, conversation.ShellInterruptedRestart:
		job.ExitCode = nil
	default:
		return errors.New("invalid shell job terminal state")
	}
	if err := validateShellJobOutput(job.Stdout, job.Stderr); err != nil {
		return err
	}
	return changed(s.queries.FinishJob(ctx, db.FinishJobParams{
		State: string(job.State), ExitCode: job.ExitCode,
		Stdout: job.Stdout, Stderr: job.Stderr, Truncated: sqliteBool(job.Truncated),
		CompletionPending: sqliteBool(job.State == conversation.ShellExited),
		JobID:             job.ID, ConversationID: scope.id, Generation: generation,
	}))
}

func shellEvents(ctx context.Context, q *db.Queries, conversationID, generation int64, limit int) ([]conversation.ShellCompletion, error) {
	rows, err := q.ListShellEvents(ctx, db.ListShellEventsParams{
		ConversationID: conversationID, Generation: generation, PageSize: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	var out []conversation.ShellCompletion
	for _, row := range rows {
		if row.ExitCode == nil {
			return nil, fmt.Errorf("read shell completion %q: missing exit code", row.JobID)
		}
		out = append(out, conversation.ShellCompletion{
			ID: row.JobID, Name: row.Name, State: conversation.ShellJobState(row.State), ExitCode: *row.ExitCode,
		})
	}
	return out, nil
}

func (s *Store) PendingJobExits(ctx context.Context, scope Scope, generation int64, limit int) ([]conversation.ShellCompletion, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 256 {
		return nil, errors.New("invalid shell exit page")
	}
	return shellEvents(ctx, s.queries, scope.id, generation, limit)
}

func (s *Store) ClaimJobExits(ctx context.Context, scope Scope, target EventTarget, limit int) (int64, []conversation.ShellCompletion, error) {
	if err := s.check(scope); err != nil {
		return 0, nil, err
	}
	if limit < 1 || limit > 8 {
		return 0, nil, errors.New("invalid shell exit claim size")
	}
	var turnID int64
	var events []conversation.ShellCompletion
	err := s.write(ctx, func(q *db.Queries) error {
		var err error
		events, err = shellEvents(ctx, q, scope.id, target.Generation, limit)
		if err != nil || len(events) == 0 {
			return err
		}
		turnID, err = eventTurn(ctx, q, scope.id, target)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(struct {
			Events []conversation.ShellCompletion `json:"events"`
		}{events})
		if err != nil {
			return err
		}
		input := Input{Body: "Historical FlashClaw background shell completions.\n" + string(snapshot), Metadata: snapshot}
		if err := appendInput(ctx, q, scope.id, turnID, "shell_completion", input); err != nil {
			return err
		}
		for _, event := range events {
			if err := changed(q.ClaimShellEvent(ctx, db.ClaimShellEventParams{
				ConversationID: scope.id, Generation: target.Generation, JobID: event.ID,
			})); err != nil {
				return err
			}
		}
		return nil
	})
	for _, event := range events {
		servicelog.Debug(ctx, "background shell exit claim finished", zap.String("job_id", event.ID),
			zap.Int64("conversation_id", scope.id), zap.Int64("sqlite_turn_id", turnID), zap.Int("exit_code", event.ExitCode),
			zap.Bool("claimed", err == nil), zap.Error(err))
	}
	if err != nil {
		return 0, nil, fmt.Errorf("claim shell exits: %w", err)
	}
	return turnID, events, nil
}
