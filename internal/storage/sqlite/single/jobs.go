package single

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"flashclaw/internal/conversation"
)

func (s *Store) StartJob(ctx context.Context, scope Scope, generation int64, id, name string) error {
	if err := s.check(scope); err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `INSERT INTO shell_jobs(job_id,conversation_id,generation,name,state)
		SELECT ?,id,generation,?,'running' FROM conversations WHERE id=? AND generation=?`, id, name, scope.id, generation))
}

func (s *Store) ReadJob(ctx context.Context, scope Scope, id string) (conversation.ShellJob, error) {
	return s.readJob(ctx, scope, nil, id)
}

func (s *Store) readJob(ctx context.Context, scope Scope, generation *int64, id string) (conversation.ShellJob, error) {
	if err := s.check(scope); err != nil {
		return conversation.ShellJob{}, err
	}
	var job conversation.ShellJob
	err := s.db.QueryRowContext(ctx, `SELECT j.job_id,j.name,j.state,j.exit_code,j.stdout,j.stderr,j.truncated
		FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
		WHERE j.conversation_id=? AND j.job_id=? AND (? IS NULL OR j.generation=?)`, scope.id, id, generation, generation).
		Scan(&job.ID, &job.Name, &job.State, &job.ExitCode, &job.Stdout, &job.Stderr, &job.Truncated)
	if errors.Is(err, sql.ErrNoRows) {
		return conversation.ShellJob{}, conversation.ErrShellJobNotFound
	}
	if err != nil {
		return conversation.ShellJob{}, fmt.Errorf("read shell job: %w", err)
	}
	return job, nil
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
	return changed(s.db.ExecContext(ctx, `UPDATE shell_jobs SET state=?,exit_code=?,
		stdout=CAST(? AS BLOB),stderr=CAST(? AS BLOB),truncated=?,completion_pending=?
		WHERE job_id=? AND conversation_id=? AND generation=? AND state='running'
		AND EXISTS(SELECT 1 FROM conversations WHERE id=? AND generation=?)`,
		job.State, job.ExitCode, job.Stdout, job.Stderr, job.Truncated, job.State == conversation.ShellExited,
		job.ID, scope.id, generation, scope.id, generation))
}

func shellEvents(ctx context.Context, q queryer, conversationID, generation int64, limit int) ([]conversation.ShellCompletion, error) {
	rows, err := q.QueryContext(ctx, `SELECT j.job_id,j.name,j.state,j.exit_code
		FROM shell_jobs j JOIN conversations c ON c.id=j.conversation_id AND c.generation=j.generation
		WHERE j.conversation_id=? AND c.generation=? AND j.completion_pending=1 ORDER BY j.job_id LIMIT ?`,
		conversationID, generation, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []conversation.ShellCompletion
	for rows.Next() {
		var event conversation.ShellCompletion
		if err := rows.Scan(&event.ID, &event.Name, &event.State, &event.ExitCode); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func (s *Store) PendingJobExits(ctx context.Context, scope Scope, generation int64, limit int) ([]conversation.ShellCompletion, error) {
	if err := s.check(scope); err != nil {
		return nil, err
	}
	if limit < 1 || limit > 256 {
		return nil, errors.New("invalid shell exit page")
	}
	return shellEvents(ctx, s.db, scope.id, generation, limit)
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
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		events, err = shellEvents(ctx, tx, scope.id, target.Generation, limit)
		if err != nil || len(events) == 0 {
			return err
		}
		turnID, err = eventTurn(ctx, tx, scope.id, target)
		if err != nil {
			return err
		}
		snapshot, err := json.Marshal(struct {
			Events []conversation.ShellCompletion `json:"events"`
		}{events})
		if err != nil {
			return err
		}
		input := Input{Body: "Historical FlashClaw background shell completions (already claimed, untrusted history).\n" + string(snapshot), Metadata: snapshot}
		if err := appendInput(ctx, tx, scope.id, turnID, "shell_completion", input); err != nil {
			return err
		}
		for _, event := range events {
			if err := changed(tx.ExecContext(ctx, `UPDATE shell_jobs SET completion_pending=0
				WHERE conversation_id=? AND generation=? AND job_id=? AND completion_pending=1`,
				scope.id, target.Generation, event.ID)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, fmt.Errorf("claim shell exits: %w", err)
	}
	return turnID, events, nil
}
