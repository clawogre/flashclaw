//go:build unix

package tasks_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
	"git.wolfogre.com/clawogre/flashclaw/internal/tasks"
)

var scope = tasks.Scope{Owner: tasks.Owner{ChatID: -1001234, UserID: 19}, ThreadID: 42}

func taskStore(t *testing.T, path string) *sqlite.Store {
	t.Helper()
	store, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func startTaskWorker(t *testing.T, store tasks.Store, workspace string, logger *zap.Logger) (*tasks.Manager, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	manager, err := tasks.New(ctx, scope.Owner, store, workspace, logger)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Work()
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("background worker did not stop")
		}
	})
	t.Cleanup(stop)
	return manager, stop
}

func await(t *testing.T, check func() bool) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	for !check() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("condition did not become true")
		}
	}
}

func taskAt(t *testing.T, m *tasks.Manager, id int64, status tasks.Status) tasks.Task {
	t.Helper()
	var task tasks.Task
	await(t, func() bool {
		var err error
		task, err = m.Get(t.Context(), scope, id)
		if err != nil {
			t.Fatal(err)
		}
		return task.Status == status
	})
	return task
}

func register(t *testing.T, m *tasks.Manager, msgID int, spec tasks.Spec) int64 {
	t.Helper()
	id, err := m.Register(t.Context(), tasks.Launch{Scope: scope, MessageID: msgID}, spec)
	if err != nil || id <= 0 {
		t.Fatalf("register task = %d, %v", id, err)
	}
	return id
}

func TestManagedPipelineStopsOrValidatesResult(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	for _, tc := range []struct {
		name       string
		testStep   string
		finalStep  string
		requireURL bool
		wantStep   string
		diagnostic tasks.Diagnostic
		exit       int
	}{
		{
			name: "test failure skips fake PR stage", testStep: "printf private-test-output >&2; exit 7",
			finalStep: "touch unexpected-pr", wantStep: "测试", diagnostic: tasks.StepExit, exit: 7, requireURL: true,
		},
		{
			name: "plain URL and an earlier marker do not count", testStep: "printf 'FLASHCLAW_TASK_URL=https://forge.example.invalid/old\n'",
			finalStep: "printf 'https://forge.example.invalid/generic\n'; printf 'FLASHCLAW_TASK_URL=https://forge.example.invalid/stderr\n' >&2",
			wantStep:  "发布结果", diagnostic: tasks.ResultMissing, requireURL: true,
		},
		{
			name: "invalid marker", testStep: "true", finalStep: "printf 'FLASHCLAW_TASK_URL=https://forge.example.invalid/pr?token=fixture\n'",
			wantStep: "发布结果", diagnostic: tasks.ResultInvalid, requireURL: true,
		},
		{
			name: "truncated stdout", testStep: "true",
			finalStep: "printf 'FLASHCLAW_TASK_URL=https://forge.example.invalid/pr\n'; printf '%018000d' 0",
			wantStep:  "发布结果", diagnostic: tasks.ResultTruncated, requireURL: true,
		},
		{
			name: "background process with redirected streams", testStep: "sleep 8 >/dev/null 2>&1 &",
			finalStep: "touch unexpected-pr", wantStep: "测试", diagnostic: tasks.StepAsync,
		},
		{
			name: "detached process with inherited pipes", testStep: "setsid sleep 3 &",
			finalStep: "touch unexpected-pr", wantStep: "测试", diagnostic: tasks.StepAsync,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.HasPrefix(tc.testStep, "setsid ") {
				if _, err := exec.LookPath("setsid"); err != nil {
					t.Skip("setsid unavailable")
				}
			}
			workspace := t.TempDir()
			store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			m, _ := startTaskWorker(t, store, workspace, zap.NewNop())
			id := register(t, m, 100, tasks.Spec{
				Description: "验证变更", RequireResultURL: tc.requireURL,
				Steps: []tasks.Step{
					{Name: "准备", Command: "shopt -q login_shell && printf done > prepared"},
					{Name: "测试", Command: tc.testStep},
					{Name: "发布结果", Command: tc.finalStep},
				},
			})
			task := taskAt(t, m, id, tasks.Failed)
			if task.Step != tc.wantStep || task.Diagnostic != tc.diagnostic || task.ExitCode != tc.exit ||
				task.ResultURL != "" || task.Notification != tasks.NotificationPending {
				t.Fatalf("terminal record = %+v", task)
			}
			if _, err := os.Stat(filepath.Join(workspace, "prepared")); err != nil {
				t.Fatalf("first local stage did not complete: %v", err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "unexpected-pr")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stage after failure ran: %v", err)
			}
		})
	}
}

func TestManagedTaskQueueAndProcessGroupCancellation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	workspace := t.TempDir()
	store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	m, _ := startTaskWorker(t, store, workspace, zap.NewNop())
	spec := tasks.Spec{Description: "测试进程组", Steps: []tasks.Step{
		{Name: "等待子进程", Command: "(sleep 2; touch child-survived) & touch child-started; wait"},
		{Name: "后续步骤", Command: "touch canceled-task-continued"},
	}}
	turn, stopTurn := context.WithCancel(t.Context())
	id, err := m.Register(turn, tasks.Launch{Scope: scope, MessageID: 1}, spec)
	stopTurn()
	if err != nil {
		t.Fatal(err)
	}
	await(t, func() bool {
		_, err := os.Stat(filepath.Join(workspace, "child-started"))
		return err == nil
	})
	firstChild := time.Now()
	queuedSpec := tasks.Spec{Description: "验证队列", Steps: []tasks.Step{{Name: "运行", Command: "true"}}}
	cancelSpec := tasks.Spec{Description: "等待取消", Steps: []tasks.Step{{Name: "运行", Command: "touch canceled-queue-ran"}}}
	queued := register(t, m, 2, cancelSpec)
	for msgID := 3; msgID <= 9; msgID++ {
		register(t, m, msgID, queuedSpec)
	}
	if _, err := m.Register(t.Context(), tasks.Launch{Scope: scope, MessageID: 10}, queuedSpec); !errors.Is(err, tasks.ErrQueueFull) {
		t.Fatalf("register when queue full = %v", err)
	}
	if dup := register(t, m, 1, queuedSpec); dup != id {
		t.Fatalf("duplicate launch ID = %d, want %d", dup, id)
	}
	otherTopic := scope
	otherTopic.ThreadID++
	if _, err := m.Cancel(t.Context(), otherTopic, id); !errors.Is(err, tasks.ErrNotFound) {
		t.Fatalf("cross-topic cancellation = %v", err)
	}
	if canceled, err := m.Cancel(t.Context(), scope, queued); err != nil || canceled.Status != tasks.Canceled {
		t.Fatalf("cancel queued = %+v, %v", canceled, err)
	}
	last := register(t, m, 10, queuedSpec)
	if canceling, err := m.Cancel(t.Context(), scope, id); err != nil || canceling.Status != tasks.Running || !canceling.CancelRequested {
		t.Fatalf("cancel running = %+v, %v", canceling, err)
	}
	canceled := taskAt(t, m, id, tasks.Canceled)
	if canceled.Step != "等待子进程" || canceled.Notification != tasks.NotificationPending {
		t.Fatalf("canceled running task = %+v", canceled)
	}
	taskAt(t, m, last, tasks.Succeeded)
	// A child that survived cancellation would write its witness after two seconds.
	time.Sleep(time.Until(firstChild.Add(2100 * time.Millisecond)))
	for _, file := range []string{"child-survived", "canceled-task-continued", "canceled-queue-ran"} {
		if _, err := os.Stat(filepath.Join(workspace, file)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected witness %s: %v", file, err)
		}
	}
}

type rejectedTaskInsert struct {
	tasks.Store
	commitBeforeError bool
}

func (s rejectedTaskInsert) InsertTask(ctx context.Context, launch tasks.Launch, description string) (int64, error) {
	if s.commitBeforeError {
		if _, err := s.Store.InsertTask(ctx, launch, description); err != nil {
			return 0, err
		}
	}
	return 0, errors.New("fixture-secret in storage failure")
}

func TestManagedTaskNeverStartsAfterRegistrationError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
	}{
		{"rejected", false},
		{"ambiguous commit", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
			core, logs := observer.New(zap.WarnLevel)
			m, stop := startTaskWorker(t, rejectedTaskInsert{store, tc.committed}, workspace, zap.New(core))
			spec := tasks.Spec{Description: "验证注册", Steps: []tasks.Step{{Name: "启动", Command: "touch should-not-run"}}}
			launch := tasks.Launch{Scope: scope, MessageID: 1}
			id, err := m.Register(t.Context(), launch, spec)
			stop()
			if id != 0 || err == nil || strings.Contains(err.Error(), "fixture-secret") {
				t.Fatalf("failed registration = %d, %v", id, err)
			}
			if id, err := store.FindTaskLaunch(t.Context(), launch); tc.committed {
				if err != nil {
					t.Fatal(err)
				}
				task := taskAt(t, m, id, tasks.Interrupted)
				if task.Step != "" || task.Notification != tasks.NotificationPending {
					t.Fatalf("uncertain registration reached execution: %+v", task)
				}
			} else if !errors.Is(err, tasks.ErrNotFound) {
				t.Fatalf("failed registration left durable row: %v", err)
			}
			if _, err := os.Stat(filepath.Join(workspace, "should-not-run")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("command ran after registration failed: %v", err)
			}
			logged := logs.FilterMessage("Background task registration failed").All()
			if len(logged) != 1 || logged[0].ContextMap()["error_type"] == nil ||
				strings.Contains(fmt.Sprint(logged), "fixture-secret") {
				t.Errorf("expected type-only registration error logging: %+v", logged)
			}
		})
	}
}

func TestManagedTaskDispatcherWaitsForAckWithoutBlockingWorker(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	workspace := t.TempDir()
	store := taskStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m, err := tasks.New(ctx, scope.Owner, store, workspace, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	acks, notifications := make(chan int64, 2), make(chan int64, 2)
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(m.Work)
	wg.Go(func() {
		m.Dispatch(func(ctx context.Context, task tasks.Task) error {
			acks <- task.ID
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func(ctx context.Context, task tasks.Task) error {
			row, err := store.GetTask(ctx, task.Scope, task.ID)
			if err != nil || row.Notification != tasks.NotificationAttempting {
				t.Errorf("delivery for #%d started without a durable attempt: %+v, %v", task.ID, row, err)
			}
			notifications <- task.ID
			return nil
		})
	})
	defer func() { cancel(); wg.Wait() }()
	receive := func(ch <-chan int64) int64 {
		t.Helper()
		select {
		case id := <-ch:
			return id
		case <-time.After(4 * time.Second):
			t.Fatal("dispatcher did not deliver")
			return 0
		}
	}
	spec := tasks.Spec{Description: "快速任务", Steps: []tasks.Step{{Name: "执行", Command: "true"}}}
	first := register(t, m, 40, spec)
	if id := receive(acks); id != first {
		t.Fatalf("first acknowledgement was for #%d", id)
	}
	second := register(t, m, 41, spec)
	for _, id := range []int64{first, second} {
		task := taskAt(t, m, id, tasks.Succeeded)
		if task.Notification != tasks.NotificationPending {
			t.Fatalf("notification was claimed while acknowledgement was in flight: %+v", task)
		}
	}
	close(release)
	if id := receive(acks); id != second {
		t.Fatalf("second acknowledgement was for #%d", id)
	}
	for _, want := range []int64{first, second} {
		if id := receive(notifications); id != want {
			t.Fatalf("terminal notification for #%d, want #%d", id, want)
		}
	}
}

func TestManagedTasksAreNotReplayedAfterServiceRestart(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BASH_ENV", "")
	workspace := t.TempDir()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	store := taskStore(t, path)
	m, stop := startTaskWorker(t, store, workspace, zap.NewNop())
	first := register(t, m, 1, tasks.Spec{Description: "正在执行", Steps: []tasks.Step{
		{Name: "工作", Command: "printf run >> started; sleep 20"},
	}})
	await(t, func() bool {
		_, err := os.Stat(filepath.Join(workspace, "started"))
		return err == nil
	})
	spec := tasks.Spec{Description: "等待执行", Steps: []tasks.Step{{Name: "工作", Command: "touch replayed"}}}
	second := register(t, m, 2, spec)
	taskAt(t, m, second, tasks.Queued)
	stop()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = taskStore(t, path)
	m, _ = startTaskWorker(t, store, workspace, zap.NewNop())
	for _, id := range []int64{first, second} {
		task := taskAt(t, m, id, tasks.Interrupted)
		if task.Notification != tasks.NotificationPending {
			t.Fatalf("recovered task = %+v", task)
		}
	}
	if id := register(t, m, 2, spec); id != second {
		t.Fatalf("duplicate launch after restart = #%d, want #%d", id, second)
	}
	last := register(t, m, 3, tasks.Spec{Description: "新任务", Steps: []tasks.Step{{Name: "工作", Command: "true"}}})
	taskAt(t, m, last, tasks.Succeeded)
	if got, err := os.ReadFile(filepath.Join(workspace, "started")); err != nil || string(got) != "run" {
		t.Fatalf("running task executed again: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "replayed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queued task executed after restart: %v", err)
	}
}
