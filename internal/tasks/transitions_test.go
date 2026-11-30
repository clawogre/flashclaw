//go:build unix

package tasks_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
)

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for a task transition")
		var zero T
		return zero
	}
}

type committedInsert struct {
	tasks.Store
	after func(context.Context, int64)
}

func (s committedInsert) InsertTask(ctx context.Context, launch tasks.Launch, description string) (int64, error) {
	id, err := s.Store.InsertTask(ctx, launch, description)
	if err == nil {
		s.after(ctx, id)
	}
	return id, err
}

func TestManagedTaskQueuedCancelAndDuplicateDuringAckTimeout(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	workspace := t.TempDir()
	store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	inserted, letRegisterReturn := make(chan int64, 1), make(chan struct{})
	wrapped := committedInsert{store, func(ctx context.Context, id int64) {
		if id == 1 {
			inserted <- id
			select {
			case <-letRegisterReturn:
			case <-ctx.Done():
			}
		}
	}}
	m, err := tasks.New(ctx, scope.Owner, wrapped, workspace, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	ackStarted, releaseAck := make(chan int64, 2), make(chan struct{})
	terminal := make(chan tasks.Task, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		m.Dispatch(func(ctx context.Context, task tasks.Task) error {
			ackStarted <- task.ID
			select {
			case <-releaseAck:
				return context.DeadlineExceeded
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func(_ context.Context, task tasks.Task) error {
			terminal <- task
			return nil
		})
	})
	defer func() { stop(); wg.Wait() }()

	spec := tasks.Spec{Description: "取消排队任务", Steps: []tasks.Step{{Name: "执行", Command: "touch canceled-ran"}}}
	launch := tasks.Launch{Scope: scope, MessageID: 1}
	type registration struct {
		id  int64
		err error
	}
	enroll := func() <-chan registration {
		result := make(chan registration, 1)
		wg.Go(func() {
			id, err := m.Register(ctx, launch, spec)
			result <- registration{id, err}
		})
		return result
	}
	first := enroll()
	id := receive(t, inserted)
	duplicate := enroll()
	type cancellation struct {
		task tasks.Task
		err  error
	}
	cancelResult := make(chan cancellation, 1)
	wg.Go(func() {
		task, err := m.Cancel(ctx, scope, id)
		cancelResult <- cancellation{task, err}
	})
	close(letRegisterReturn)
	if ack := receive(t, ackStarted); ack != id {
		t.Fatalf("acknowledgement = #%d, want #%d", ack, id)
	}
	for _, result := range []<-chan registration{first, duplicate} {
		if got := receive(t, result); got.id != id || got.err != nil {
			t.Fatalf("registration = %+v, want #%d", got, id)
		}
	}
	if got := receive(t, cancelResult); got.err != nil || got.task.Status != tasks.Canceled {
		t.Fatalf("queued cancel = %+v", got)
	}
	row, err := store.GetTask(t.Context(), scope, id)
	if err != nil || row.Status != tasks.Canceled || row.Notification != tasks.NotificationPending {
		t.Fatalf("terminal row while acknowledgement was in flight = %+v, %v", row, err)
	}
	close(releaseAck)
	if got := receive(t, terminal); got.ID != id || got.Status != tasks.Canceled {
		t.Fatalf("terminal send = %+v", got)
	}
	wg.Go(m.Work)
	next := register(t, m, 2, tasks.Spec{Description: "继续执行", Steps: []tasks.Step{{Name: "执行", Command: "true"}}})
	taskAt(t, m, next, tasks.Succeeded)
	// The second task's acknowledgement follows any accidentally duplicated one.
	if ack := receive(t, ackStarted); ack != next {
		t.Fatalf("unexpected duplicate acknowledgement #%d", ack)
	}
	if got := receive(t, terminal); got.ID != next {
		t.Fatalf("unexpected duplicate terminal send #%d", got.ID)
	}
	if _, err := os.Stat(filepath.Join(workspace, "canceled-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled queued job executed: %v", err)
	}
}

type uncertainCancel struct {
	tasks.Store
	cancelCaller context.CancelFunc
	failRead     bool
}

func (s uncertainCancel) RequestTaskCancel(ctx context.Context, scope tasks.Scope, id int64) (tasks.Task, error) {
	if _, err := s.Store.RequestTaskCancel(ctx, scope, id); err != nil {
		return tasks.Task{}, err
	}
	s.cancelCaller()
	return tasks.Task{}, context.Canceled
}

func (s uncertainCancel) GetTask(ctx context.Context, scope tasks.Scope, id int64) (tasks.Task, error) {
	if s.failRead {
		return tasks.Task{}, context.DeadlineExceeded
	}
	return s.Store.GetTask(ctx, scope, id)
}

func TestManagedTaskSignalsCommittedCancellationAfterReturningError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	for _, tc := range []struct {
		name     string
		failRead bool
	}{
		{"fresh scoped read", false},
		{"matching active handle during read outage", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			commandCtx, cancelCommand := context.WithCancel(t.Context())
			defer cancelCommand()
			wrapped := uncertainCancel{Store: store, cancelCaller: cancelCommand, failRead: tc.failRead}
			m, _ := startTaskWorker(t, wrapped, workspace, zap.NewNop())
			id := register(t, m, 1, tasks.Spec{Description: "验证取消写入", Steps: []tasks.Step{
				{Name: "等候", Command: "touch started; exec sleep 120"},
			}})
			await(t, func() bool { _, err := os.Stat(filepath.Join(workspace, "started")); return err == nil })
			task, err := m.Cancel(commandCtx, scope, id)
			if tc.failRead {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancel with read unavailable = %v", err)
				}
			} else if err != nil || task.Status != tasks.Running || !task.CancelRequested {
				t.Fatalf("cancel after acknowledged DB update = %+v, %v", task, err)
			}
			await(t, func() bool {
				row, err := store.GetTask(t.Context(), scope, id)
				if err != nil {
					t.Fatal(err)
				}
				return row.Status == tasks.Canceled && row.Notification == tasks.NotificationPending
			})
		})
	}
}

func TestManagedTaskQueuedCancelReleasesSlotAfterReturningError(t *testing.T) {
	store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	commandCtx, cancelCommand := context.WithCancel(t.Context())
	defer cancelCommand()
	m, err := tasks.New(t.Context(), scope.Owner, uncertainCancel{
		Store: store, cancelCaller: cancelCommand, failRead: true,
	}, t.TempDir(), zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	spec := tasks.Spec{Description: "验证取消排队", Steps: []tasks.Step{{Name: "运行", Command: "true"}}}
	id := register(t, m, 1, spec)
	if _, err := m.Cancel(commandCtx, scope, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("ambiguous queued cancel = %v", err)
	}
	if got, err := store.GetTask(t.Context(), scope, id); err != nil || got.Status != tasks.Canceled || got.Notification != tasks.NotificationPending {
		t.Fatalf("durable queued cancel = %+v, %v", got, err)
	}
	for messageID := 2; messageID <= 9; messageID++ {
		register(t, m, messageID, spec)
	}
}

type taskWriteFaults struct {
	tasks.Store
	claim  func(context.Context, int64, string) (bool, error)
	finish func(context.Context, int64, tasks.Outcome) error
}

func (s taskWriteFaults) ClaimTask(ctx context.Context, id int64, step string) (bool, error) {
	if s.claim != nil {
		return s.claim(ctx, id, step)
	}
	return s.Store.ClaimTask(ctx, id, step)
}

func (s taskWriteFaults) FinishTask(ctx context.Context, id int64, outcome tasks.Outcome) error {
	if s.finish != nil {
		return s.finish(ctx, id, outcome)
	}
	return s.Store.FinishTask(ctx, id, outcome)
}

const fixtureResult = "https://forge.example.invalid/repo/pulls/37"

func finishedPipeline() tasks.Spec {
	return tasks.Spec{Description: "验证完成边界", RequireResultURL: true, Steps: []tasks.Step{
		{Name: "发布", Command: "touch ran; printf 'FLASHCLAW_TASK_URL=%s\n' '" + fixtureResult + "'"},
	}}
}

func TestManagedTaskCancelAndFinishAtProcessExit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	for _, beforeCommit := range []bool{true, false} {
		name := "after durable finish"
		if beforeCommit {
			name = "before durable finish"
		}
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			atFinish, release := make(chan struct{}), make(chan struct{})
			wrapped := taskWriteFaults{Store: store, finish: func(ctx context.Context, id int64, result tasks.Outcome) error {
				if !beforeCommit {
					if err := store.FinishTask(ctx, id, result); err != nil {
						return err
					}
				}
				close(atFinish)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				if beforeCommit {
					return store.FinishTask(ctx, id, result)
				}
				return nil
			}}
			m, _ := startTaskWorker(t, wrapped, workspace, zap.NewNop())
			id := register(t, m, 1, finishedPipeline())
			receive(t, atFinish)
			task, err := m.Cancel(t.Context(), scope, id)
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			if beforeCommit {
				if task.Status != tasks.Running || !task.CancelRequested || task.ResultURL != "" {
					t.Fatalf("cancel at process exit = %+v", task)
				}
				finished := taskAt(t, m, id, tasks.Canceled)
				if finished.ResultURL != "" || finished.Notification != tasks.NotificationPending {
					t.Fatalf("cancel retained a successful result: %+v", finished)
				}
			} else if task.Status != tasks.Succeeded || task.ResultURL != fixtureResult || task.CancelRequested {
				t.Fatalf("late cancellation changed durable outcome: %+v", task)
			}
		})
	}
}

func TestManagedTaskReconcilesCanceledClaimAndFinishWrites(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	for _, tc := range []struct {
		name      string
		claim     bool
		committed bool
		want      tasks.Status
	}{
		{"claim visible with error", true, true, tasks.Interrupted},
		{"finish failed before commit", false, false, tasks.Interrupted},
		{"finish visible with error", false, true, tasks.Succeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			wrapped := taskWriteFaults{Store: store}
			if tc.claim {
				wrapped.claim = func(ctx context.Context, id int64, step string) (bool, error) {
					if ok, err := store.ClaimTask(ctx, id, step); err != nil || !ok {
						return ok, err
					}
					return false, context.Canceled
				}
			} else {
				wrapped.finish = func(ctx context.Context, id int64, outcome tasks.Outcome) error {
					if tc.committed {
						if err := store.FinishTask(ctx, id, outcome); err != nil {
							return err
						}
					}
					return context.Canceled
				}
			}
			m, stop := startTaskWorker(t, wrapped, workspace, zap.NewNop())
			id := register(t, m, 1, finishedPipeline())
			got := taskAt(t, m, id, tc.want)
			stop()
			_, err := os.Stat(filepath.Join(workspace, "ran"))
			if tc.claim && !errors.Is(err, os.ErrNotExist) || !tc.claim && err != nil {
				t.Fatalf("unexpected subprocess execution: %v", err)
			}
			if got.Notification != tasks.NotificationPending || (got.ResultURL == fixtureResult) != (tc.want == tasks.Succeeded) {
				t.Fatalf("reconciled task: %+v", got)
			}
		})
	}
}

func TestManagedTaskFirstCommitDuringShutdownBecomesInterrupted(t *testing.T) {
	workspace := t.TempDir()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	store := taskStore(t, path)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	m, err := tasks.New(ctx, scope.Owner, committedInsert{store, func(context.Context, int64) { stop() }}, workspace, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); m.Work() }()
	id := register(t, m, 1, finishedPipeline())
	receive(t, stopped)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = taskStore(t, path)
	m, _ = startTaskWorker(t, store, workspace, zap.NewNop())
	got := taskAt(t, m, id, tasks.Interrupted)
	if got.Notification != tasks.NotificationPending || got.Step != "" {
		t.Fatalf("startup changed an unstarted task incorrectly: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(workspace, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shutdown or restart executed an unstarted task: %v", err)
	}
}
