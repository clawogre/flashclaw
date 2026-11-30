package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
)

var _ conversation.ShellJobStore = (*Store)(nil)

func (s *Store) ShellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	generation, err := s.q.ShellGeneration(ctx, db.ShellGenerationParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err != nil {
		return 0, fmt.Errorf("load shell session: %w", err)
	}
	return generation, nil
}

func (s *Store) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id string) (bool, error) {
	n, err := s.q.CreateShellJob(ctx, db.CreateShellJobParams{
		ID: id, ChatID: scope.ChatID, ThreadID: int64(scope.ThreadID), Generation: scope.Generation,
	})
	if err != nil {
		return false, fmt.Errorf("create shell job: %w", err)
	}
	return n == 1, nil
}

func (s *Store) ReadShellJob(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, error) {
	row, err := s.q.ReadShellJob(ctx, db.ReadShellJobParams{
		ID: id, ChatID: scope.ChatID, ThreadID: int64(scope.ThreadID), Generation: scope.Generation,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return conversation.ShellJob{}, conversation.ErrShellJobNotFound
	}
	if err != nil {
		return conversation.ShellJob{}, fmt.Errorf("read shell job: %w", err)
	}
	job := conversation.ShellJob{
		ID: id, State: conversation.ShellJobState(row.State),
		ShellJobOutput: conversation.ShellJobOutput{Stdout: string(row.Stdout), Stderr: string(row.Stderr), Truncated: row.Truncated != 0},
	}
	if row.ExitCode.Valid {
		code := int(row.ExitCode.Int64)
		job.ExitCode = &code
	}
	return job, nil
}

func (s *Store) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	arg := db.SaveShellJobParams{
		ID: job.ID, ChatID: scope.ChatID, ThreadID: int64(scope.ThreadID), Generation: scope.Generation,
		State: string(job.State), Stdout: []byte(job.Stdout), Stderr: []byte(job.Stderr),
	}
	if job.ExitCode != nil {
		arg.ExitCode = sql.NullInt64{Int64: int64(*job.ExitCode), Valid: true}
	}
	if job.Truncated {
		arg.Truncated = 1
	}
	n, err := s.q.SaveShellJob(ctx, arg)
	if err != nil {
		return fmt.Errorf("save shell job: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("save shell job: expected 1 affected row, got %d", n)
	}
	return nil
}

func (s *Store) InterruptShellJobs(ctx context.Context, chatID int64) error {
	if err := s.q.InterruptShellJobs(ctx, chatID); err != nil {
		return fmt.Errorf("recover shell jobs: %w", err)
	}
	return nil
}
