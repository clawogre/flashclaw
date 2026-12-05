package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"flashclaw/internal/conversation"
	"flashclaw/internal/storage/sqlite/db"
)

var _ conversation.ShellCompletionStore = (*Store)(nil)

func (s *Store) ShellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	generation, err := s.q.ShellGeneration(ctx, db.ShellGenerationParams{ChatID: key.ChatID, ThreadID: int64(key.ThreadID)})
	if err != nil {
		return 0, fmt.Errorf("load shell session: %w", err)
	}
	return generation, nil
}

func (s *Store) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id, name string) (bool, error) {
	n, err := s.q.CreateShellJob(ctx, db.CreateShellJobParams{
		ID: id, ChatID: scope.ChatID, ThreadID: int64(scope.ThreadID), Generation: scope.Generation, Name: name,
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
		ID: id, Name: row.Name, State: conversation.ShellJobState(row.State),
		Stdout: string(row.Stdout), Stderr: string(row.Stderr), Truncated: row.Truncated != 0,
	}
	if row.ExitCode.Valid {
		code := int(row.ExitCode.Int64)
		job.ExitCode = &code
	}
	return job, nil
}

func (s *Store) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	n, err := s.q.SaveShellJob(ctx, shellJobParams(scope, job))
	if err != nil {
		return fmt.Errorf("save shell job: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("save shell job: expected 1 affected row, got %d", n)
	}
	return nil
}

func shellJobParams(scope conversation.ShellJobScope, job conversation.ShellJob) db.SaveShellJobParams {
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
	return arg
}

func (s *Store) RecordShellExit(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	if job.State != conversation.ShellExited || job.ExitCode == nil {
		return false, errors.New("observed shell exit status required")
	}
	arg := shellJobParams(scope, job)
	pending, err := s.q.RecordShellExit(ctx, db.RecordShellExitParams{
		ID: arg.ID, ChatID: arg.ChatID, ThreadID: arg.ThreadID, Generation: arg.Generation,
		ExitCode: arg.ExitCode, Stdout: arg.Stdout, Stderr: arg.Stderr, Truncated: arg.Truncated,
	})
	if err != nil {
		return false, fmt.Errorf("record shell exit: %w", err)
	}
	return pending == 1, nil
}

func (s *Store) PendingShellCompletionTopics(ctx context.Context, chatID int64, limit int) ([]int, error) {
	if limit <= 0 {
		return nil, errors.New("positive pending shell completion topic limit required")
	}
	threads, err := s.q.PendingShellCompletionTopics(ctx, db.PendingShellCompletionTopicsParams{ChatID: chatID, TopicLimit: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("list pending shell completion topics: %w", err)
	}
	return topicIDs(threads), nil
}

func (s *Store) TakeShellCompletions(ctx context.Context, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	return takeShellCompletions(ctx, s.q, scope, limit)
}

func takeShellCompletions(ctx context.Context, q *db.Queries, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	if limit <= 0 {
		return nil, errors.New("positive shell completion claim limit required")
	}
	rows, err := q.TakeShellCompletions(ctx, db.TakeShellCompletionsParams{
		ChatID: scope.ChatID, ThreadID: int64(scope.ThreadID), Generation: scope.Generation, EventLimit: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("claim shell completions: %w", err)
	}
	// SQLite leaves the order of RETURNING rows unspecified.
	slices.SortFunc(rows, func(a, b db.TakeShellCompletionsRow) int { return cmp.Compare(a.ID, b.ID) })
	events := make([]conversation.ShellCompletion, 0, len(rows))
	for _, row := range rows {
		events = append(events, conversation.ShellCompletion{ID: row.ID, Name: row.Name, State: conversation.ShellExited, ExitCode: int(row.ExitCode.Int64)})
	}
	return events, nil
}

func (s *Store) InterruptShellJobs(ctx context.Context, chatID int64) error {
	if err := s.q.InterruptShellJobs(ctx, chatID); err != nil {
		return fmt.Errorf("recover shell jobs: %w", err)
	}
	return nil
}
