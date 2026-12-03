//go:build unix

package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite"
)

var shellTestScope = conversation.ShellJobScope{ChatID: -20, ThreadID: 42}

func openShellTestStore(t *testing.T, path string) *sqlite.Store {
	t.Helper()
	s, err := sqlite.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func newTestBackgroundShells(t *testing.T, lifetime context.Context, store conversation.ShellJobStore, workspace string) *BackgroundShells {
	t.Helper()
	shells, err := NewBackgroundShells(lifetime, store, []int64{shellTestScope.ChatID}, workspace, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(shells.Close)
	return shells
}

func shellFixtureWait(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("shell fixture timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func shellToolCall[T any](t *testing.T, ctx context.Context, set *TurnTools, name string, args any) T {
	t.Helper()
	input, err := json.Marshal(args)
	require.NoError(t, err)
	output := set.Execute(ctx, name, string(input)).Output
	var result T
	if strings.HasPrefix(output, `{"error":`) || json.Unmarshal([]byte(output), &result) != nil {
		t.Fatalf("%s returned %s", name, output)
	}
	return result
}

func TestBackgroundShellLiveAndTerminalOutput(t *testing.T) {
	workspace := shellTestWorkspace(t)
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("HOME"), ".bash_profile"), []byte("export FLASHCLAW_BG_PROFILE=loaded\n"), 0600))
	t.Setenv("FLASHCLAW_BG_FIXTURE", "inherited")
	store := openShellTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
	shells := newTestBackgroundShells(t, t.Context(), store, workspace)
	registry := New(workspace)
	if got := registry.Execute(t.Context(), "start_shell", `{}`); got != `{"error":"unknown tool"}` {
		t.Fatalf("workspace registry exposed start_shell: %s", got)
	}
	if got := registry.Execute(t.Context(), "shell_status", `{}`); got != `{"error":"unknown tool"}` {
		t.Fatalf("workspace registry exposed shell_status: %s", got)
	}

	turn, cancel := context.WithCancel(t.Context())
	defer cancel()
	var progress []string
	turn = WithActivitySink(turn, func(name, detail string) { progress = append(progress, name+" "+detail) })
	set := ForTurn(shells.WithTools(WithTelegramTurn(turn), shellTestScope, func() bool { return true }), registry)
	for _, tc := range []struct{ label, args, want string }{
		{"missing", `{"command":"printf invalid > invalid"}`, "name must be one nonblank line"},
		{"old description", `{"command":"printf invalid > invalid","description":"old value"}`, "invalid tool arguments"},
		{"new and old fields", `{"command":"printf invalid > invalid","name":"新任务","description":"old value"}`, "invalid tool arguments"},
		{"multiline", `{"command":"printf invalid > invalid","name":"bad\nline"}`, "name must be one nonblank line"},
		{"control", `{"command":"printf invalid > invalid","name":"bad\u0000name"}`, "name must be one nonblank line"},
		{"blank", `{"command":"printf invalid > invalid","name":" "}`, "name must be one nonblank line"},
		{"over 20 Unicode characters", fmt.Sprintf(`{"command":"printf invalid > invalid","name":%q}`, strings.Repeat("构", 21)), "name must be one nonblank line"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			bad := set.Execute(turn, "start_shell", tc.args)
			require.Contains(t, bad.Output, tc.want)
			require.Empty(t, progress)
		})
	}
	require.True(t, conversation.ValidShellJobName(strings.Repeat("构", 20)))
	if _, err := os.Stat(filepath.Join(workspace, "invalid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid command created a file: %v", err)
	}
	command := fmt.Sprintf(`printf '%%s|%%s|%%s\n' "$PWD" "$FLASHCLAW_BG_PROFILE" "$FLASHCLAW_BG_FIXTURE"; printf early >&2
while [[ ! -e release ]]; do sleep .02; done
printf '%%0*d' %d 0; printf '%%0*d' %d 0 >&2
exit 27`, maxShellOutputBytes+1, maxShellOutputBytes+1)
	started := shellToolCall[shellStartResult](t, turn, set, "start_shell", StartShellArgs{Command: command, Name: "构建 RPM"})
	if len(started.ID) < 26 || started.State != conversation.ShellRunning || len(progress) != 1 || progress[0] != "start_shell 构建 RPM" {
		t.Fatalf("start = %+v, progress = %v", started, progress)
	}
	cancel()
	id := map[string]string{"id": started.ID}
	if got := set.Execute(t.Context(), "shell_status", `{}`); got.Output != `{"error":"tool call canceled"}` {
		t.Fatalf("expired turn exposed a job: %s", got.Output)
	}

	ctx := t.Context()
	if got := set.Execute(ctx, "write_file", `{"path":"canceled","content":"fixture","create":true}`); got.Output != `{"error":"tool call canceled"}` {
		t.Fatalf("expired turn reached the workspace: %s", got.Output)
	}
	_, err := os.Stat(filepath.Join(workspace, "canceled"))
	require.ErrorIs(t, err, os.ErrNotExist)
	readOnly := ForTurn(shells.WithTools(WithTelegramTurn(ctx), shellTestScope, nil), registry)
	require.True(t, hasDefinition(readOnly.Definitions(), "start_shell"))
	got := readOnly.Execute(ctx, "start_shell", `{"command":"printf denied > denied","name":"Disabled fixture"}`)
	require.Contains(t, got.Output, "start_shell is unavailable")
	require.Nil(t, got.Terminal)
	_, err = os.Stat(filepath.Join(workspace, "denied"))
	require.ErrorIs(t, err, os.ErrNotExist)
	workspacePath, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	prefix := workspacePath + "|loaded|inherited\n"
	shellFixtureWait(t, func() bool {
		live := shellToolCall[conversation.ShellJob](t, ctx, readOnly, "shell_status", id)
		if live.ID != started.ID || live.State != conversation.ShellRunning || live.ExitCode != nil || live.Truncated {
			t.Fatalf("live status = %+v", live)
		}
		return live.Stdout == prefix && live.Stderr == "early"
	})
	sync := shellToolCall[shellResult](t, ctx, readOnly, "run_shell", ShellArgs{Command: "printf sync; exit 3", Description: "Check synchronous shell"})
	if sync != (shellResult{ExitCode: 3, Stdout: "sync"}) {
		t.Fatalf("synchronous shell = %+v", sync)
	}
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0600))
	shellFixtureWait(t, func() bool {
		job := shellToolCall[conversation.ShellJob](t, ctx, readOnly, "shell_status", id)
		if job.State == conversation.ShellRunning {
			return false
		}
		if job.State != conversation.ShellExited || job.ExitCode == nil || *job.ExitCode != 27 || !job.Truncated ||
			job.Stdout != prefix+strings.Repeat("0", maxShellOutputBytes-len(prefix)) ||
			job.Stderr != "early"+strings.Repeat("0", maxShellOutputBytes-len("early")) {
			t.Fatalf("terminal state = %s, exit = %v, truncated = %v, stdout/stderr lengths = %d/%d",
				job.State, job.ExitCode, job.Truncated, len(job.Stdout), len(job.Stderr))
		}
		return true
	})
}

func TestBackgroundShellAdmission(t *testing.T) {
	t.Run("launch failure is terminal", func(t *testing.T) {
		store := openShellTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
		shells := newTestBackgroundShells(t, t.Context(), store, filepath.Join(t.TempDir(), "missing"))
		job, err := shells.start(t.Context(), shellTestScope, "printf start", "fixture")
		if err != nil || job.ID == "" || job.State != conversation.ShellLaunchFailed {
			t.Fatalf("start = %+v, %v", job, err)
		}
		got, err := store.ReadShellJob(t.Context(), shellTestScope, job.ID)
		if err != nil || got.State != conversation.ShellLaunchFailed || got.ExitCode != nil || got.Stdout != "" || got.Stderr != "" {
			t.Fatalf("persisted launch failure = %+v, %v", got, err)
		}
		if topics, err := store.PendingShellCompletionTopics(t.Context(), shellTestScope.ChatID, 1); err != nil || len(topics) != 0 {
			t.Fatalf("failed launch queued completion = %v, %v", topics, err)
		}
	})
	t.Run("global running job cap across chats and failed reset", func(t *testing.T) {
		ctx := t.Context()
		store := openShellTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
		other := shellTestScope
		other.ChatID--
		shells, err := NewBackgroundShells(ctx, store, []int64{shellTestScope.ChatID, other.ChatID}, shellTestWorkspace(t), zap.NewNop(), nil)
		require.NoError(t, err)
		t.Cleanup(shells.Close)
		if got, ok := shells.Scope(ctx, other.Key); !ok || got != other {
			t.Fatalf("other authorized chat scope = %+v, %v", got, ok)
		}
		denied := other.Key
		denied.ChatID--
		if _, ok := shells.Scope(ctx, denied); ok {
			t.Fatal("unauthorized chat got shell tools")
		}
		var existing string
		for range maxBackgroundShells {
			got, err := shells.start(ctx, shellTestScope, "exec sleep 30", "fixture")
			if err != nil || got.State != conversation.ShellRunning {
				t.Fatalf("start = %+v, %v", got, err)
			}
			existing = got.ID
		}
		if got, err := shells.start(ctx, other, "printf blocked", "fixture"); err == nil || got.ID != "" {
			t.Fatalf("start above limit = %+v, %v", got, err)
		}
		if _, err := shells.status(ctx, other, existing); !errors.Is(err, conversation.ErrShellJobNotFound) {
			t.Fatalf("cross-chat job lookup error = %v", err)
		}
		failed := errors.New("fixture reset error")
		if err := shells.ResetTopic(ctx, shellTestScope.Key, func(context.Context) error { return failed }); err != failed {
			t.Fatalf("reset returned %v", err)
		}
		if got, err := shells.status(ctx, shellTestScope, existing); err != nil || got.State != conversation.ShellRunning {
			t.Fatalf("job after failed reset = %+v, %v", got, err)
		}
		require.NoError(t, shells.ResetTopic(ctx, shellTestScope.Key, func(ctx context.Context) error {
			return store.ResetContext(ctx, shellTestScope.Key)
		}))
		newScope := shellTestScope
		newScope.Generation++
		if got, err := shells.start(ctx, shellTestScope, "printf stale", "fixture"); err == nil || got.ID != "" {
			t.Fatalf("start in stale session = %+v, %v", got, err)
		}
		if got, err := shells.start(ctx, newScope, "exit 0", "fixture"); err != nil || got.State != conversation.ShellRunning {
			t.Fatalf("start after reset = %+v, %v", got, err)
		}
	})
}

type shellLifecycleStore struct {
	conversation.ShellJobStore
	afterCreate  func()
	beforeFinish func(conversation.ShellJob)
}

func (s shellLifecycleStore) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id, name string) (bool, error) {
	created, err := s.ShellJobStore.CreateShellJob(ctx, scope, id, name)
	if created && s.afterCreate != nil {
		s.afterCreate()
	}
	return created, err
}

func (s shellLifecycleStore) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	if job.State != conversation.ShellRunning && scope == shellTestScope && s.beforeFinish != nil {
		s.beforeFinish(job)
	}
	return s.ShellJobStore.SaveShellJob(ctx, scope, job)
}

func waitShellTest[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %T", ch)
		var zero T
		return zero
	}
}

func TestBackgroundShellLifecycleRaces(t *testing.T) {
	t.Run("shutdown overtakes launch", func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
		defer stop()
		store := openShellTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
		workspace := shellTestWorkspace(t)
		lifetime, cancel := context.WithCancel(ctx)
		defer cancel()
		reserved, release := make(chan struct{}), make(chan struct{})
		delayed := shellLifecycleStore{ShellJobStore: store, afterCreate: func() {
			close(reserved)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}}
		shells := newTestBackgroundShells(t, lifetime, delayed, workspace)
		started := make(chan shellStartResult, 1)
		go func() {
			job, err := shells.start(ctx, shellTestScope, "printf forbidden > ran", "fixture")
			assert.NoError(t, err)
			started <- job
		}()
		waitShellTest(t, ctx, reserved)
		cancel()
		close(release)
		result := waitShellTest(t, ctx, started)
		shells.Close()
		job, err := store.ReadShellJob(ctx, shellTestScope, result.ID)
		if err != nil || job.State != conversation.ShellInterruptedRestart || job.ExitCode != nil {
			t.Fatalf("interrupted reservation = %+v, %v", job, err)
		}
		if _, err := os.Stat(filepath.Join(workspace, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("shell reached execution during shutdown: %v", err)
		}
	})

	t.Run("reset and shutdown wait for completion", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		store := openShellTestStore(t, filepath.Join(t.TempDir(), "private", "history.sqlite3"))
		completed, release := make(chan conversation.ShellJob, 1), make(chan struct{})
		delayed := shellLifecycleStore{ShellJobStore: store, beforeFinish: func(job conversation.ShellJob) {
			completed <- job
			select {
			case <-release:
			case <-ctx.Done():
			}
		}}
		shells := newTestBackgroundShells(t, ctx, delayed, shellTestWorkspace(t))
		if _, err := shells.start(ctx, shellTestScope, "exit 19", "fixture"); err != nil {
			t.Fatal(err)
		}
		actual := waitShellTest(t, ctx, completed)
		if actual.State != conversation.ShellExited || actual.ExitCode == nil || *actual.ExitCode != 19 {
			t.Fatalf("finish before interruption = %+v", actual)
		}
		reset, committed := make(chan error, 1), make(chan struct{})
		go func() {
			reset <- shells.ResetTopic(ctx, shellTestScope.Key, func(ctx context.Context) error {
				err := store.ResetContext(ctx, shellTestScope.Key)
				close(committed)
				return err
			})
		}()
		waitShellTest(t, ctx, committed)
		newScope := shellTestScope
		newScope.Generation++
		if _, err := shells.start(ctx, newScope, "exit 0", "fixture"); err == nil || !strings.Contains(err.Error(), "resetting") {
			t.Fatalf("start while reset was draining = %v", err)
		}
		otherScope := shellTestScope
		otherScope.ThreadID++
		other, err := shells.start(ctx, otherScope, "exec sleep 30", "fixture")
		if err != nil || other.State != conversation.ShellRunning {
			t.Fatalf("other topic blocked by reset: %+v, %v", other, err)
		}
		closed := make(chan struct{})
		go func() {
			shells.Close()
			close(closed)
		}()
		shellFixtureWait(t, func() bool {
			job, err := store.ReadShellJob(ctx, otherScope, other.ID)
			return err == nil && job.State == conversation.ShellInterruptedRestart
		})
		select {
		case <-closed:
			t.Error("close returned with pending final state")
		case err := <-reset:
			t.Errorf("reset returned with pending final state: %v", err)
			return
		default:
		}
		close(release)
		require.NoError(t, waitShellTest(t, ctx, reset))
		waitShellTest(t, ctx, closed)
	})
}

func TestBackgroundShellShutdownAndRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	workspace := shellTestWorkspace(t)
	store := openShellTestStore(t, path)
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	shells := newTestBackgroundShells(t, lifetime, store, workspace)
	running, err := shells.start(ctx, shellTestScope, "printf once >> launches; printf partial; exec sleep 30", "fixture")
	if err != nil || running.State != conversation.ShellRunning {
		t.Fatalf("running start = %+v, %v", running, err)
	}
	exited, err := shells.start(ctx, shellTestScope, "printf completed; exit 0", "fixture")
	if err != nil || exited.State != conversation.ShellRunning {
		t.Fatalf("short command start = %+v, %v", exited, err)
	}
	shellFixtureWait(t, func() bool {
		live, liveErr := store.ReadShellJob(ctx, shellTestScope, running.ID)
		done, doneErr := store.ReadShellJob(ctx, shellTestScope, exited.ID)
		return liveErr == nil && live.Stdout == "partial" && doneErr == nil && done.State == conversation.ShellExited
	})
	stop()
	shells.Close()
	require.NoError(t, store.Close())
	reopened := openShellTestStore(t, path)
	current := newTestBackgroundShells(t, ctx, reopened, workspace)
	set := ForTurn(current.WithTools(ctx, shellTestScope, nil), nil)
	interrupted := shellToolCall[conversation.ShellJob](t, ctx, set, "shell_status", map[string]string{"id": running.ID})
	if interrupted.State != conversation.ShellInterruptedRestart || interrupted.ExitCode == nil || *interrupted.ExitCode != -1 || interrupted.Stdout != "partial" {
		t.Fatalf("interrupted job = %+v", interrupted)
	}
	finished := shellToolCall[conversation.ShellJob](t, ctx, set, "shell_status", map[string]string{"id": exited.ID})
	if finished.State != conversation.ShellExited || finished.ExitCode == nil || *finished.ExitCode != 0 || finished.Stdout != "completed" {
		t.Fatalf("finished job = %+v", finished)
	}
	if launches, err := os.ReadFile(filepath.Join(workspace, "launches")); err != nil || string(launches) != "once" {
		t.Fatalf("launches = %q, %v", launches, err)
	}
}

func TestBackgroundShellAbruptRestart(t *testing.T) {
	if path := os.Getenv("FLASHCLAW_SHELL_CRASH_DB"); path != "" {
		store := openShellTestStore(t, path)
		shells := newTestBackgroundShells(t, t.Context(), store, os.Getenv("FLASHCLAW_SHELL_CRASH_WORKSPACE"))
		job, err := shells.start(t.Context(), shellTestScope, "printf once >> launches; sleep 60 & printf '%s\n' \"$!\"; wait", "fixture")
		if err != nil || job.State != conversation.ShellRunning {
			t.Fatalf("crash fixture start = %+v, %v", job, err)
		}
		shellFixtureWait(t, func() bool {
			snapshot, err := store.ReadShellJob(t.Context(), shellTestScope, job.ID)
			return err == nil && strings.HasSuffix(snapshot.Stdout, "\n")
		})
		fmt.Println(job.ID)
		time.Sleep(time.Minute)
		t.Fatal("crash fixture process was not stopped")
	}
	if runtime.GOOS != "linux" {
		t.Skip("process-state assertion requires procfs")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workspace := shellTestWorkspace(t)
	path := filepath.Join(t.TempDir(), "private", "history.sqlite3")
	fixture := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBackgroundShellAbruptRestart$")
	fixture.Env = append(os.Environ(), "FLASHCLAW_SHELL_CRASH_DB="+path, "FLASHCLAW_SHELL_CRASH_WORKSPACE="+workspace)
	fixture.Stderr = os.Stderr
	pipe, err := fixture.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, fixture.Start())
	defer func() { _ = fixture.Process.Kill(); _ = fixture.Wait() }()
	r := bufio.NewScanner(pipe)
	if !r.Scan() || len(r.Text()) < 26 {
		t.Fatalf("crash fixture job ID = %q, %v", r.Text(), r.Err())
	}
	jobID := r.Text()
	store := openShellTestStore(t, path)
	before, err := store.ReadShellJob(ctx, shellTestScope, jobID)
	if err != nil || before.State != conversation.ShellRunning {
		t.Fatalf("job before crash = %+v, %v", before, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(before.Stdout))
	if err != nil || pid <= 1 {
		t.Fatalf("fixture child PID = %q, %v", before.Stdout, err)
	}
	proc := fmt.Sprintf("/proc/%d/stat", pid)
	if _, err := os.Stat(proc); err != nil {
		t.Fatalf("fixture child was not running: %v", err)
	}
	require.NoError(t, fixture.Process.Kill())
	require.Error(t, fixture.Wait(), "fixture exited successfully after SIGKILL")
	require.NoError(t, store.Close())
	reopened := openShellTestStore(t, path)
	after := newTestBackgroundShells(t, ctx, reopened, workspace)
	status, err := after.status(ctx, shellTestScope, jobID)
	if err != nil || status.State != conversation.ShellInterruptedRestart || status.ExitCode != nil || status.Stdout != before.Stdout {
		t.Fatalf("job after crash = %+v, %v", status, err)
	}
	shellFixtureWait(t, func() bool {
		body, err := os.ReadFile(proc)
		if errors.Is(err, os.ErrNotExist) {
			return true
		}
		if err != nil {
			t.Fatal(err)
		}
		i := strings.LastIndex(string(body), ") ")
		return i >= 0 && strings.HasPrefix(string(body[i+2:]), "Z ")
	})
	if launches, err := os.ReadFile(filepath.Join(workspace, "launches")); err != nil || string(launches) != "once" {
		t.Fatalf("launches after crash = %q, %v", launches, err)
	}
}
