// Package tasks manages the lifecycle of explicitly launched background jobs.
package tasks

import (
	"context"
	"errors"
)

type Owner struct {
	ChatID int64
	UserID int64
}

type Scope struct {
	Owner
	ThreadID int
}

type Launch struct {
	Scope
	MessageID int
}

type Status string

const (
	Queued      Status = "queued"
	Running     Status = "running"
	Succeeded   Status = "succeeded"
	Failed      Status = "failed"
	Canceled    Status = "canceled"
	Interrupted Status = "interrupted"
)

type Diagnostic string

const (
	StepError       Diagnostic = "step_error"
	StepExit        Diagnostic = "step_exit"
	StepAsync       Diagnostic = "step_async"
	TimeLimit       Diagnostic = "time_limit"
	ResultMissing   Diagnostic = "result_missing"
	ResultInvalid   Diagnostic = "result_invalid"
	ResultTruncated Diagnostic = "result_truncated"
)

type Notification string

const (
	NotificationPending    Notification = "pending"
	NotificationAttempting Notification = "attempting"
	NotificationSent       Notification = "sent"
)

type Outcome struct {
	Status     Status
	Diagnostic Diagnostic
	ExitCode   int
	ResultURL  string
}

type Task struct {
	ID int64
	Scope
	Description     string
	Step            string
	CancelRequested bool
	Outcome
	Notification Notification
}

var (
	ErrNotFound  = errors.New("task not found")
	ErrQueueFull = errors.New("background task queue is full")
)

const ListLimit = 10

// Store persists task metadata and conditional transitions. Command specs belong
// to the manager and are never needed to read or recover a task.
type Store interface {
	FindTaskLaunch(context.Context, Launch) (int64, error)
	InsertTask(context.Context, Launch, string) (int64, error)
	GetTask(context.Context, Scope, int64) (Task, error)
	ListTasks(context.Context, Scope) ([]Task, error)
	ClaimTask(context.Context, int64, string) (bool, error)
	SetTaskStep(context.Context, int64, string) (bool, error)
	RequestTaskCancel(context.Context, Scope, int64) (Task, error)
	FinishTask(context.Context, int64, Outcome) error
	InterruptTask(context.Context, int64) error
	RecoverTasks(context.Context, Owner) error
	NextTaskNotification(context.Context, Owner) (Task, error)
	AttemptTaskNotification(context.Context, Owner, int64) (bool, error)
	ConfirmTaskNotification(context.Context, Owner, int64) error
}
