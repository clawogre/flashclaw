package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
)

var _ tasks.Store = (*Store)(nil)

func (s *Store) FindTaskLaunch(ctx context.Context, launch tasks.Launch) (int64, error) {
	id, err := s.q.FindTaskLaunch(ctx, db.FindTaskLaunchParams{
		ChatID: launch.ChatID, UserID: launch.UserID, ThreadID: int64(launch.ThreadID), MessageID: int64(launch.MessageID),
	})
	if err != nil {
		return 0, taskStoreError("find background task launch", err)
	}
	return id, nil
}

func (s *Store) InsertTask(ctx context.Context, launch tasks.Launch, description string) (int64, error) {
	id, err := s.q.InsertTask(ctx, db.InsertTaskParams{
		ChatID: launch.ChatID, UserID: launch.UserID, ThreadID: int64(launch.ThreadID), MessageID: int64(launch.MessageID),
		Description: description,
	})
	if err != nil {
		return 0, fmt.Errorf("insert background task: %w", err)
	}
	return id, nil
}

func (s *Store) GetTask(ctx context.Context, scope tasks.Scope, id int64) (tasks.Task, error) {
	row, err := s.q.GetTask(ctx, db.GetTaskParams{ChatID: scope.ChatID, UserID: scope.UserID, ThreadID: int64(scope.ThreadID), ID: id})
	if err != nil {
		return tasks.Task{}, taskStoreError("read background task", err)
	}
	return storedTask(row), nil
}

func (s *Store) ListTasks(ctx context.Context, scope tasks.Scope) ([]tasks.Task, error) {
	rows, err := s.q.ListTasks(ctx, db.ListTasksParams{
		ChatID: scope.ChatID, UserID: scope.UserID, ThreadID: int64(scope.ThreadID), TaskLimit: tasks.ListLimit,
	})
	if err != nil {
		return nil, fmt.Errorf("list background tasks: %w", err)
	}
	result := make([]tasks.Task, 0, len(rows))
	for _, row := range rows {
		result = append(result, storedTask(row))
	}
	return result, nil
}

func (s *Store) ClaimTask(ctx context.Context, id int64, step string) (bool, error) {
	n, err := s.q.ClaimTask(ctx, db.ClaimTaskParams{ID: id, Step: step})
	if err != nil {
		return false, fmt.Errorf("claim background task: %w", err)
	}
	return n == 1, nil
}

func (s *Store) SetTaskStep(ctx context.Context, id int64, step string) (bool, error) {
	n, err := s.q.SetTaskStep(ctx, db.SetTaskStepParams{ID: id, Step: step})
	if err != nil {
		return false, fmt.Errorf("update background task step: %w", err)
	}
	return n == 1, nil
}

func (s *Store) RequestTaskCancel(ctx context.Context, scope tasks.Scope, id int64) (tasks.Task, error) {
	row, err := s.q.RequestTaskCancel(ctx, db.RequestTaskCancelParams{
		ChatID: scope.ChatID, UserID: scope.UserID, ThreadID: int64(scope.ThreadID), ID: id,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return s.GetTask(ctx, scope, id)
	}
	if err != nil {
		return tasks.Task{}, fmt.Errorf("request background task cancellation: %w", err)
	}
	return storedTask(row), nil
}

func (s *Store) FinishTask(ctx context.Context, id int64, result tasks.Outcome) error {
	n, err := s.q.FinishTask(ctx, db.FinishTaskParams{
		ID: id, Status: string(result.Status), Diagnostic: string(result.Diagnostic),
		ExitCode: int64(result.ExitCode), ResultUrl: result.ResultURL,
	})
	return taskTransition("finish background task", n, err)
}

func (s *Store) InterruptTask(ctx context.Context, id int64) error {
	if err := s.q.InterruptTask(ctx, id); err != nil {
		return fmt.Errorf("interrupt background task: %w", err)
	}
	return nil
}

func (s *Store) RecoverTasks(ctx context.Context, owner tasks.Owner) error {
	if err := s.q.RecoverTasks(ctx, db.RecoverTasksParams{ChatID: owner.ChatID, UserID: owner.UserID}); err != nil {
		return fmt.Errorf("recover background tasks: %w", err)
	}
	return nil
}

func (s *Store) NextTaskNotification(ctx context.Context, owner tasks.Owner) (tasks.Task, error) {
	row, err := s.q.NextTaskNotification(ctx, db.NextTaskNotificationParams{ChatID: owner.ChatID, UserID: owner.UserID})
	if err != nil {
		return tasks.Task{}, taskStoreError("read pending task notification", err)
	}
	return storedTask(row), nil
}

func (s *Store) AttemptTaskNotification(ctx context.Context, owner tasks.Owner, id int64) (bool, error) {
	n, err := s.q.AttemptTaskNotification(ctx, db.AttemptTaskNotificationParams{ChatID: owner.ChatID, UserID: owner.UserID, ID: id})
	if err != nil {
		return false, fmt.Errorf("claim task notification: %w", err)
	}
	return n == 1, nil
}

func (s *Store) ConfirmTaskNotification(ctx context.Context, owner tasks.Owner, id int64) error {
	n, err := s.q.ConfirmTaskNotification(ctx, db.ConfirmTaskNotificationParams{ChatID: owner.ChatID, UserID: owner.UserID, ID: id})
	return taskTransition("confirm task notification", n, err)
}

func storedTask(row db.BackgroundTask) tasks.Task {
	return tasks.Task{
		ID: row.ID, Scope: tasks.Scope{Owner: tasks.Owner{ChatID: row.ChatID, UserID: row.UserID}, ThreadID: int(row.ThreadID)},
		Description: row.Description, Step: row.Step, CancelRequested: row.CancelRequested != 0,
		Outcome: tasks.Outcome{
			Status: tasks.Status(row.Status), Diagnostic: tasks.Diagnostic(row.Diagnostic),
			ExitCode: int(row.ExitCode), ResultURL: row.ResultUrl,
		},
		Notification: tasks.Notification(row.Notification),
	}
}

func taskStoreError(operation string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return tasks.ErrNotFound
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func taskTransition(operation string, n int64, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	if n != 1 {
		return fmt.Errorf("%s: expected one affected row, got %d", operation, n)
	}
	return nil
}
