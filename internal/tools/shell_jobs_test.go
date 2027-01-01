//go:build unix

package tools

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"flashclaw/internal/conversation"
	"flashclaw/internal/generatedid"
	"flashclaw/internal/servicelog"
	"flashclaw/internal/storage/sqlite"
	"flashclaw/internal/storage/sqlite/storetest"
)

var shellTestScope = conversation.ShellJobScope{ChatID: -20, ThreadID: 42}

type shellTestStore struct {
	sqlite.ChannelJobs
	database  *sqlite.Store
	channels  *sqlite.Channels
	histories map[conversation.Key]*sqlite.TextHistory
}

func openShellTestStore(t *testing.T, dir string) *shellTestStore {
	t.Helper()
	database, channels := storetest.Open(t, dir)
	fixture := &shellTestStore{database: database, channels: channels, histories: make(map[conversation.Key]*sqlite.TextHistory)}
	fixture.bind(t, shellTestScope.Key)
	return fixture
}

func (s *shellTestStore) bind(t *testing.T, key conversation.Key) {
	t.Helper()
	identity := storetest.TelegramIdentity(key)
	if key.ChatID == 0 {
		identity = sqlite.Identity{Channel: "feishu", Connector: "fixture", Principal: "fixture",
			ChatKind: "private", Chat: "synthetic-chat", Thread: "root"}
	}
	session := storetest.Bind(t, s.channels, identity, key)
	s.Bind(session)
	s.histories[key] = session.History
}

func (s *shellTestStore) sessionContext(ctx context.Context, key conversation.Key) context.Context {
	return conversation.New(nil, s.histories[key], key).WithSessionID(ctx)
}

func (s *shellTestStore) ResetContext(ctx context.Context, key conversation.Key) error {
	return s.histories[key].ResetContext(ctx, key)
}

func (s *shellTestStore) claimExits(ctx context.Context, scope conversation.ShellJobScope, limit int) ([]conversation.ShellCompletion, error) {
	history := s.histories[scope.Key]
	id, events, err := history.ClaimShellExits(ctx, scope, 0, limit)
	if err == nil && id != 0 {
		err = history.FinishSilentTurn(ctx, scope.Key, id)
	}
	return events, err
}

func newTestBackgroundShells(t *testing.T, lifetime context.Context, store shellJobs, workspace string) *BackgroundShells {
	t.Helper()
	shells := NewScopedBackgroundShells(WithShellHandoffDelayForTest(lifetime, 0), store, []int64{shellTestScope.ChatID}, false, workspace, zap.NewNop(), nil)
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
	store := openShellTestStore(t, t.TempDir())
	shells := newTestBackgroundShells(t, WithShellQueryWaitForTest(t.Context(), 0), store, workspace)
	registry := New(workspace)
	for _, old := range []string{"run_shell", "start_shell", "shell_status"} {
		require.JSONEq(t, `{"error":"unknown tool"}`, registry.Execute(t.Context(), old, `{}`))
	}
	require.JSONEq(t, `{"error":"unknown tool"}`, registry.Execute(t.Context(), "query_command", `{}`))

	turn, cancel := context.WithCancel(t.Context())
	defer cancel()
	var progress []string
	turn = WithActivitySink(turn, func(name, detail string) { progress = append(progress, name+" "+detail) })
	set := ForTurn(store.sessionContext(shells.WithTools(WithTelegramTurn(turn), shellTestScope, func() bool { return true }), shellTestScope.Key), registry)
	for _, tc := range []struct{ label, args, want string }{
		{"missing", `{"command":"printf invalid > invalid"}`, "description must be one nonblank line"},
		{"legacy field", `{"command":"printf invalid > invalid","name":"旧任务","description":"新任务"}`, "invalid tool arguments"},
		{"multiline", `{"command":"printf invalid > invalid","description":"bad\nline"}`, "description must be one nonblank line"},
		{"control", `{"command":"printf invalid > invalid","description":"bad\u0000name"}`, "description must be one nonblank line"},
		{"blank", `{"command":"printf invalid > invalid","description":" "}`, "description must be one nonblank line"},
		{"over 80 Unicode characters", fmt.Sprintf(`{"command":"printf invalid > invalid","description":%q}`, strings.Repeat("构", 81)), "description must be one nonblank line"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			bad := set.Execute(turn, "exec_command", tc.args)
			require.Contains(t, bad.Output, tc.want)
			require.Empty(t, progress)
		})
	}
	if _, err := os.Stat(filepath.Join(workspace, "invalid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid command created a file: %v", err)
	}
	command := fmt.Sprintf(`printf once >> launches; printf '%%s|%%s|%%s\n' "$PWD" "$FLASHCLAW_BG_PROFILE" "$FLASHCLAW_BG_FIXTURE"; printf early >&2
while [[ ! -e release ]]; do sleep .02; done
printf '%%0*d' %d 0; printf '%%0*d' %d 0 >&2
exit 27`, maxShellOutputBytes+1, maxShellOutputBytes+1)
	started := shellToolCall[shellStartResult](t, turn, set, "exec_command", ShellArgs{Command: command, Description: "构建 RPM"})
	require.True(t, generatedid.Valid(generatedid.Job, started.ID))
	require.Equal(t, conversation.ShellRunning, started.State)
	require.Equal(t, []string{"exec_command 构建 RPM", "shell_handoff 构建 RPM"}, progress)
	cancel()
	id := map[string]string{"id": started.ID}
	if got := set.Execute(t.Context(), "query_command", `{}`); got.Output != `{"error":"tool call canceled"}` {
		t.Fatalf("expired turn exposed a job: %s", got.Output)
	}

	ctx := t.Context()
	if got := set.Execute(ctx, "write_file", `{"path":"canceled","content":"fixture","create":true}`); got.Output != `{"error":"tool call canceled"}` {
		t.Fatalf("expired turn reached the workspace: %s", got.Output)
	}
	_, err := os.Stat(filepath.Join(workspace, "canceled"))
	require.ErrorIs(t, err, os.ErrNotExist)
	queryCtx := shells.WithTools(WithTelegramTurn(ctx), shellTestScope, nil)
	withoutBase := ForTurn(queryCtx, nil)
	withNoPermission := withoutBase.Execute(ctx, "exec_command", `{"command":"touch denied","description":"Unbound shell fixture"}`)
	require.Contains(t, withNoPermission.Output, "unavailable in this Telegram turn")
	_, err = os.Stat(filepath.Join(workspace, "denied"))
	require.ErrorIs(t, err, os.ErrNotExist)
	readOnly := ForTurn(queryCtx, registry)
	workspacePath, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	prefix := workspacePath + "|loaded|inherited\n"
	shellFixtureWait(t, func() bool {
		live := shellToolCall[conversation.ShellJob](t, ctx, readOnly, "query_command", id)
		if live.ID != started.ID || live.State != conversation.ShellRunning || live.ExitCode != nil || live.Truncated {
			t.Fatalf("live status = %+v", live)
		}
		return live.Stdout == prefix && live.Stderr == "early"
	})
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0600))
	shellFixtureWait(t, func() bool {
		job := shellToolCall[conversation.ShellJob](t, ctx, readOnly, "query_command", id)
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
	launches, err := os.ReadFile(filepath.Join(workspace, "launches"))
	require.NoError(t, err)
	require.Equal(t, "once", string(launches))
	events, err := store.claimExits(ctx, shellTestScope, 2)
	require.NoError(t, err)
	require.Equal(t, []conversation.ShellCompletion{{ID: started.ID, Name: "构建 RPM", State: conversation.ShellExited, ExitCode: 27}}, events)
}

func TestShellHandoffPreservesCapturedOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	workspace := shellTestWorkspace(t)
	t.Setenv("FLASHCLAW_SESSION_ID", "inherited-spoof")
	store := openShellTestStore(t, t.TempDir())
	shells := newTestBackgroundShells(t, ctx, store, workspace)
	changed := make(chan struct{}, 1)
	job, err := shells.launch(store.sessionContext(ctx, shellTestScope.Key), shellTestScope, func() bool { return true }, `
		printf '%s\n' "$FLASHCLAW_SESSION_ID"; printf early >&2
		while [[ ! -e release ]]; do sleep .01; done
		printf '%s\n' "$FLASHCLAW_SESSION_ID"; printf late >&2
	`, "fixture", changed)
	require.NoError(t, err)
	id, err := store.histories[shellTestScope.Key].SessionID(ctx, shellTestScope.Key)
	require.NoError(t, err)
	require.True(t, generatedid.Valid(generatedid.Session, id))
	require.Equal(t, "inherited-spoof", os.Getenv("FLASHCLAW_SESSION_ID"))
	threshold := make(chan time.Time, 1)
	type result struct {
		value any
		err   error
	}
	outcome := make(chan result, 1)
	go func() {
		value, err := shells.awaitHandoff(ctx, func() bool { return true }, job, changed, threshold)
		outcome <- result{value, err}
	}()
	shellFixtureWait(t, func() bool {
		return job.process.output() == (conversation.ShellJobOutput{Stdout: id + "\n", Stderr: "early"})
	})
	threshold <- time.Time{}
	got := waitShellTest(t, ctx, outcome)
	require.NoError(t, got.err)
	started := got.value.(shellStartResult)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0600))
	shellFixtureWait(t, func() bool {
		job, _, err := shells.status(ctx, shellTestScope, started.ID)
		require.NoError(t, err)
		if job.State == conversation.ShellRunning {
			return false
		}
		require.Equal(t, conversation.ShellExited, job.State)
		require.Equal(t, conversation.ShellJobOutput{Stdout: id + "\n" + id + "\n", Stderr: "earlylate"}, job.ShellJobOutput)
		return true
	})
}

func TestManagedShellRequiresSessionID(t *testing.T) {
	ctx := t.Context()
	workspace := shellTestWorkspace(t)
	t.Setenv("FLASHCLAW_SESSION_ID", "ses_ABCDEFGHIJKLMNOP")
	store := openShellTestStore(t, t.TempDir())
	shells := newTestBackgroundShells(t, ctx, store, workspace)
	bound := shells.WithTools(WithTelegramTurn(ctx), shellTestScope, func() bool { return true })
	otherKey := shellTestScope.Key
	otherKey.ThreadID++
	store.bind(t, otherKey)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"missing scope", bound, "session ID scope is unavailable"},
		{"wrong scope", store.sessionContext(bound, otherKey), "session ID scope does not match tool scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := ForTurn(tc.ctx, nil)
			result := set.Execute(ctx, "exec_command", `{"command":"touch marker","description":"Check session scope"}`)
			require.Contains(t, result.Output, tc.want)
			require.NoFileExists(t, filepath.Join(workspace, "marker"))
		})
	}
}

func TestExecShellShortCommands(t *testing.T) {
	ctx := t.Context()
	workspace := shellTestWorkspace(t)
	store := openShellTestStore(t, t.TempDir())
	shells := NewScopedBackgroundShells(ctx, store, []int64{shellTestScope.ChatID}, false, workspace, zap.NewNop(), nil)
	t.Cleanup(shells.Close)
	for _, code := range []int{0, 7} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			var activity []string
			ctx := WithActivitySink(ctx, func(name, detail string) { activity = append(activity, name+" "+detail) })
			set := ForTurn(store.sessionContext(shells.WithTools(WithTelegramTurn(ctx), shellTestScope, func() bool { return true }), shellTestScope.Key), New(workspace))
			args := ShellArgs{Command: fmt.Sprintf("printf out; printf err >&2; exit %d", code), Description: "Check short fixture"}
			out := shellToolCall[map[string]any](t, ctx, set, "exec_command", args)
			require.Equal(t, map[string]any{"exit_code": float64(code), "stdout": "out", "stderr": "err", "truncated": false}, out)
			require.Equal(t, []string{"exec_command Check short fixture"}, activity)
			events, err := store.claimExits(ctx, shellTestScope, 2)
			require.NoError(t, err)
			require.Empty(t, events)
		})
	}
}

func TestShellCapacityBeforeSpawn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	workspace := shellTestWorkspace(t)
	store := openShellTestStore(t, t.TempDir())
	shells := newTestBackgroundShells(t, ctx, store, workspace)
	allowed := func() bool { return true }
	type attempt struct {
		index int
		job   *activeShellJob
		err   error
	}
	start := make(chan struct{})
	attempts := make(chan attempt, maxBackgroundShells+1)
	for i := range maxBackgroundShells + 1 {
		go func() {
			<-start
			command := fmt.Sprintf("printf started > started-%d; while [[ ! -e release-%d ]]; do sleep .02; done", i, i)
			job, err := shells.launch(store.sessionContext(ctx, shellTestScope.Key), shellTestScope, allowed, command, "Capacity fixture", nil)
			attempts <- attempt{index: i, job: job, err: err}
			if job != nil {
				_, _ = shells.awaitHandoff(ctx, allowed, job, nil, nil)
			}
		}()
	}
	close(start)
	var admitted []attempt
	var rejected []attempt
	for range maxBackgroundShells + 1 {
		a := waitShellTest(t, ctx, attempts)
		if a.err == nil {
			admitted = append(admitted, a)
		} else {
			rejected = append(rejected, a)
		}
	}
	require.Len(t, admitted, maxBackgroundShells)
	require.Len(t, rejected, 1)
	require.ErrorContains(t, rejected[0].err, "command was not started")
	_, err := os.Stat(filepath.Join(workspace, fmt.Sprintf("started-%d", rejected[0].index)))
	require.ErrorIs(t, err, os.ErrNotExist)

	// A full manager rejects even a short command before trying to resolve
	// its session ID. This context deliberately has no session binding.
	_, err = shells.execute(ctx, shellTestScope, allowed, ShellArgs{Command: "touch short-command", Description: "Short fixture"})
	require.ErrorContains(t, err, "command was not started")
	_, err = os.Stat(filepath.Join(workspace, "short-command"))
	require.ErrorIs(t, err, os.ErrNotExist)

	first := admitted[0]
	require.NoError(t, os.WriteFile(filepath.Join(workspace, fmt.Sprintf("release-%d", first.index)), nil, 0600))
	waitShellTest(t, ctx, first.job.done)
	job, err := shells.launch(store.sessionContext(ctx, shellTestScope.Key), shellTestScope, allowed, "printf released", "Short fixture", nil)
	require.NoError(t, err)
	result, err := shells.awaitHandoff(ctx, allowed, job, nil, nil)
	require.NoError(t, err)
	require.Equal(t, shellResult{Stdout: "released"}, result)
}

func manageTestShell(shells *BackgroundShells, name string, process backgroundProcess) *activeShellJob {
	shells.mu.Lock()
	defer shells.mu.Unlock()
	return shells.manage(shellTestScope, name, process)
}

type handoffFixtureProcess struct {
	exit        chan struct{}
	drain       chan struct{}
	stopped     chan struct{}
	reaped      chan bool
	waiting     chan struct{}
	checked     chan struct{}
	releaseReap <-chan struct{}
	onOutput    func()
	stopOnce    sync.Once
}

func newHandoffFixtureProcess() *handoffFixtureProcess {
	return &handoffFixtureProcess{
		exit: make(chan struct{}), drain: make(chan struct{}), stopped: make(chan struct{}),
		reaped: make(chan bool, 1), waiting: make(chan struct{}), checked: make(chan struct{}),
	}
}

func (p *handoffFixtureProcess) exited() <-chan struct{} {
	close(p.checked)
	return p.exit
}

func (p *handoffFixtureProcess) liveOutput() (conversation.ShellJobOutput, *conversation.ShellJobLastLines) {
	return p.output(), nil
}

func (p *handoffFixtureProcess) output() conversation.ShellJobOutput {
	if p.onOutput != nil {
		p.onOutput()
	}
	return conversation.ShellJobOutput{Stdout: "fixture"}
}

func (p *handoffFixtureProcess) stop() { p.stopOnce.Do(func() { close(p.stopped) }) }

func (p *handoffFixtureProcess) reapGuard(kill bool) {
	p.reaped <- kill
	if p.releaseReap != nil {
		<-p.releaseReap
	}
}

func (p *handoffFixtureProcess) wait() shellWaitResult {
	close(p.waiting)
	code := 7
	select {
	case <-p.drain:
	case <-p.stopped:
		code = -1
	}
	return shellWaitResult{job: conversation.ShellJob{State: conversation.ShellExited, ExitCode: &code, ShellJobOutput: p.output()}}
}

type queryShellReadFailureStore struct {
	*shellTestStore
	reads int
}

func (s *queryShellReadFailureStore) ReadShellJob(ctx context.Context, scope conversation.ShellJobScope, id string) (conversation.ShellJob, error) {
	s.reads++
	if s.reads == 2 {
		return conversation.ShellJob{}, errors.New("fixture read failure")
	}
	return s.shellTestStore.ReadShellJob(ctx, scope, id)
}

func TestQueryShellWait(t *testing.T) {
	for _, transport := range []string{"Telegram", "Feishu"} {
		for _, scenario := range []string{"completion", "timeout", "cancellation", "refresh failure", "revocation"} {
			if transport == "Telegram" && scenario == "revocation" {
				continue
			}
			t.Run(transport+"/"+scenario, func(t *testing.T) { checkQueryShellWait(t, transport == "Feishu", scenario) })
		}
	}
}

func checkQueryShellWait(t *testing.T, feishu bool, scenario string) {
	t.Helper()
	store := openShellTestStore(t, t.TempDir())
	lifetime := t.Context()
	if scenario == "timeout" || scenario == "refresh failure" {
		lifetime = WithShellQueryWaitForTest(lifetime, 10*time.Millisecond)
	}
	var jobStore shellJobs = store
	if scenario == "refresh failure" {
		jobStore = &queryShellReadFailureStore{shellTestStore: store}
	}
	var shells *BackgroundShells
	scope := shellTestScope
	if feishu {
		scope = conversation.ShellJobScope{ThreadID: -42}
		store.bind(t, scope.Key)
		shells = NewScopedBackgroundShells(lifetime, jobStore, nil, true, t.TempDir(), zap.NewNop(), nil)
		t.Cleanup(shells.Close)
	} else {
		shells = newTestBackgroundShells(t, lifetime, jobStore, t.TempDir())
	}
	snapshot := make(chan struct{})
	process := newHandoffFixtureProcess()
	process.onOutput = sync.OnceFunc(func() { close(snapshot) })
	shells.mu.Lock()
	job := shells.manage(scope, "fixture", process)
	shells.mu.Unlock()
	threshold := make(chan time.Time)
	close(threshold)
	// Start the test watchdog after fixture setup. The timeout cases use
	// the separate query wait override, not this deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	value, err := shells.awaitHandoff(ctx, func() bool { return true }, job, nil, threshold)
	require.NoError(t, err, "prepare background shell fixture")
	started, ok := value.(shellStartResult)
	require.True(t, ok)
	args := fmt.Sprintf(`{"id":%q}`, started.ID)

	var activity []string
	turn, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()
	turn = WithActivitySink(turn, func(name, detail string) {
		activity = append(activity, name+" "+detail)
	})
	var revoked atomic.Bool
	bind := func(turn context.Context, scope conversation.ShellJobScope) *TurnTools {
		if feishu {
			authorized := func(context.Context) bool { return !revoked.Load() }
			read := func(ctx context.Context, id string) (conversation.ShellJob, error) {
				return jobStore.ReadShellJob(ctx, scope, id)
			}
			return ForTurn(shells.WithFeishuLiveShellQuery(turn, scope, authorized, read), nil)
		}
		return ForTurn(shells.WithTools(WithTelegramTurn(turn), scope, nil), nil)
	}
	set := bind(turn, scope)
	if scenario == "completion" {
		other := scope
		other.ThreadID++
		require.Contains(t, bind(turn, other).Execute(ctx, "query_command", args).Output, "not found in this session")
		fresh := scope
		fresh.Generation++
		require.Contains(t, bind(turn, fresh).Execute(ctx, "query_command", args).Output, "not found in this session")
		require.Contains(t, set.Execute(ctx, "query_command", `{"id":42}`).Output, "invalid tool arguments")
		require.Contains(t, set.Execute(ctx, "query_command", `{"id":"short"}`).Output, "not found in this session")
		require.Contains(t, set.Execute(ctx, "query_command", fmt.Sprintf(`{"id":%q}`, rand.Text())).Output, "not found in this session")
		require.Empty(t, activity)
	}

	result := make(chan string, 1)
	go func() { result <- set.Execute(ctx, "query_command", args).Output }()
	waitShellTest(t, ctx, snapshot)
	switch scenario {
	case "completion":
		require.Empty(t, result)
	case "timeout":
		var running conversation.ShellJob
		require.NoError(t, json.Unmarshal([]byte(waitShellTest(t, ctx, result)), &running))
		require.Equal(t, started.ID, running.ID)
		require.Equal(t, conversation.ShellRunning, running.State)
		require.Nil(t, running.ExitCode)
		require.Equal(t, "fixture", running.Stdout)
		require.Equal(t, []string{"query_command fixture"}, activity)
	case "refresh failure":
		require.JSONEq(t, `{"error":"shell job state is unavailable"}`, waitShellTest(t, ctx, result))
		require.Empty(t, activity)
	case "revocation":
		revoked.Store(true)
	case "cancellation":
		cancelTurn()
		require.JSONEq(t, `{"error":"tool call canceled"}`, waitShellTest(t, ctx, result))
		require.Empty(t, activity)
	}
	select {
	case <-process.stopped:
		t.Fatal("query stopped the background process")
	default:
	}
	close(process.exit)
	close(process.drain)
	if scenario == "completion" {
		var completed conversation.ShellJob
		require.NoError(t, json.Unmarshal([]byte(waitShellTest(t, ctx, result)), &completed))
		require.Equal(t, started.ID, completed.ID)
		require.Equal(t, conversation.ShellExited, completed.State)
		require.Equal(t, "fixture", completed.Stdout)
		require.NotNil(t, completed.ExitCode)
		require.Equal(t, 7, *completed.ExitCode)
		require.Equal(t, []string{"query_command fixture"}, activity)
	}
	if scenario == "revocation" {
		require.JSONEq(t, `{"error":"shell job not found in this session"}`, waitShellTest(t, ctx, result))
		require.Empty(t, activity)
		revoked.Store(false)
	}
	waitShellTest(t, ctx, job.done)

	fresh := bind(ctx, scope)
	completed := shellToolCall[conversation.ShellJob](t, ctx, fresh, "query_command", map[string]string{"id": started.ID})
	require.Equal(t, conversation.ShellExited, completed.State)
	require.Equal(t, "fixture", completed.Stdout)
	require.NotNil(t, completed.ExitCode)
	require.Equal(t, 7, *completed.ExitCode)
	events, err := store.claimExits(ctx, scope, 2)
	require.NoError(t, err)
	require.Equal(t, []conversation.ShellCompletion{{ID: started.ID, Name: "fixture", State: conversation.ShellExited, ExitCode: 7}}, events)
}

func TestManagedShellGuardReleaseAtServiceCancellation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stopping bool
	}{
		{name: "normal synchronous exit"},
		{name: "service canceled before Close", stopping: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			lifetime, stop := context.WithCancel(ctx)
			defer stop()
			// Drive the waiter without scheduling the production Close callback.
			shells := &BackgroundShells{lifetime: lifetime, foreground: make(map[*activeShellJob]struct{})}
			process := newHandoffFixtureProcess()
			job := manageTestShell(shells, "fixture", process)
			waitShellTest(t, ctx, process.waiting)
			if tc.stopping {
				stop()
			}
			close(process.exit)
			close(process.drain)
			value, err := shells.awaitHandoff(ctx, func() bool { return true }, job, nil, nil)
			require.Equal(t, tc.stopping, waitShellTest(t, ctx, process.reaped))
			if tc.stopping {
				require.ErrorContains(t, err, "service is stopping")
				require.Nil(t, value)
			} else {
				require.NoError(t, err)
				require.Equal(t, shellResult{ExitCode: 7, Stdout: "fixture"}, value)
			}
			shells.Close()
		})
	}
}

func TestManagedShellInterruptBeforeHandoff(t *testing.T) {
	for _, reset := range []bool{false, true} {
		name := "shutdown"
		if reset {
			name = "reset"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store := openShellTestStore(t, t.TempDir())
			shells := newTestBackgroundShells(t, t.Context(), store, t.TempDir())
			process := newHandoffFixtureProcess()
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			process.releaseReap = release
			job := manageTestShell(shells, "fixture", process)
			result := make(chan error, 1)
			go func() {
				_, err := shells.awaitHandoff(ctx, func() bool { return true }, job, nil, nil)
				result <- err
			}()
			waitShellTest(t, ctx, process.waiting)
			joined := make(chan error, 1)
			go func() {
				if reset {
					joined <- shells.ResetTopic(ctx, shellTestScope.Key, func(ctx context.Context) error {
						return store.ResetContext(ctx, shellTestScope.Key)
					})
				} else {
					shells.Close()
					joined <- nil
				}
			}()
			waitShellTest(t, ctx, process.stopped)
			require.True(t, waitShellTest(t, ctx, process.reaped))
			select {
			case err := <-joined:
				t.Fatalf("lifecycle returned before reap: %v", err)
			default:
			}
			unblock()
			require.ErrorContains(t, waitShellTest(t, ctx, result), "shell execution interrupted")
			require.NoError(t, waitShellTest(t, ctx, joined))
			require.Empty(t, shells.foreground)
			require.Empty(t, shells.active)
			events, err := store.claimExits(ctx, shellTestScope, 1)
			require.NoError(t, err)
			require.Empty(t, events)
		})
	}
}

func TestManagedShellResetRacesWithPromotion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := openShellTestStore(t, t.TempDir())
	reserved, release := make(chan string, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	probe := shellLifecycleStore{shellJobs: store, afterCreate: func(id string) {
		reserved <- id
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	shells := newTestBackgroundShells(t, t.Context(), probe, t.TempDir())
	process := newHandoffFixtureProcess()
	job := manageTestShell(shells, "fixture", process)
	threshold := make(chan time.Time, 1)
	threshold <- time.Time{}
	activity := make(chan string, 1)
	turn := WithActivitySink(ctx, func(name, _ string) { activity <- name })
	result := make(chan error, 1)
	go func() {
		_, err := shells.awaitHandoff(turn, func() bool { return true }, job, nil, threshold)
		result <- err
	}()
	id := waitShellTest(t, ctx, reserved)
	reset := make(chan error, 1)
	go func() {
		reset <- shells.ResetTopic(ctx, shellTestScope.Key, func(ctx context.Context) error {
			return store.ResetContext(ctx, shellTestScope.Key)
		})
	}()
	waitShellTest(t, ctx, process.stopped)
	require.True(t, waitShellTest(t, ctx, process.reaped))
	unblock()
	require.ErrorContains(t, waitShellTest(t, ctx, result), "shell handoff canceled")
	require.NoError(t, waitShellTest(t, ctx, reset))
	require.Empty(t, activity)
	require.Empty(t, shells.active)
	require.Empty(t, shells.foreground)
	fresh := shellTestScope
	fresh.Generation++
	_, _, err := shells.status(ctx, fresh, id)
	require.ErrorIs(t, err, conversation.ErrShellJobNotFound)
	events, err := store.claimExits(ctx, fresh, 1)
	require.NoError(t, err)
	require.Empty(t, events)
}

type shellLaunchValidationStore struct {
	*shellTestStore
	afterGeneration func()
}

func (s shellLaunchValidationStore) ShellGeneration(ctx context.Context, key conversation.Key) (int64, error) {
	generation, err := s.shellTestStore.ShellGeneration(ctx, key)
	s.afterGeneration()
	return generation, err
}

type blockedShellSessionLookup struct {
	*sqlite.TextHistory
	resolved chan struct{}
	release  <-chan struct{}
}

func (s blockedShellSessionLookup) SessionID(ctx context.Context, key conversation.Key) (string, error) {
	id, err := s.TextHistory.SessionID(ctx, key)
	close(s.resolved)
	select {
	case <-s.release:
		return id, err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestManagedShellLifecycleDuringSessionLookup(t *testing.T) {
	for _, tc := range []struct{ name, launchError string }{
		{"committed reset", "shell session has changed"},
		{"failed reset", "shell session has changed"},
		{"shutdown", "background shell service is stopping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			store := openShellTestStore(t, t.TempDir())
			other := shellTestScope
			other.ThreadID++
			store.bind(t, other.Key)
			workspace := shellTestWorkspace(t)
			shells := newTestBackgroundShells(t, ctx, store, workspace)

			resolved, release := make(chan struct{}), make(chan struct{})
			lookup := blockedShellSessionLookup{TextHistory: store.histories[shellTestScope.Key], resolved: resolved, release: release}
			turn := conversation.New(nil, lookup, shellTestScope.Key).WithSessionID(ctx)
			stale := make(chan error, 1)
			go func() {
				_, err := shells.execute(turn, shellTestScope, func() bool { return true }, ShellArgs{
					Command: "printf stale > stale-marker", Description: "fixture",
				})
				stale <- err
			}()
			waitShellTest(t, ctx, resolved)

			// Another conversation must be able to launch while the lookup is blocked.
			otherLaunch := make(chan error, 1)
			go func() {
				_, err := startTestShell(store, shells, ctx, other, "exec sleep 30", "fixture")
				otherLaunch <- err
			}()
			require.NoError(t, waitShellTest(t, ctx, otherLaunch))

			resetFailure := errors.New("fixture reset error")
			lifecycleDone := make(chan error, 1)
			go func() {
				if tc.name == "shutdown" {
					shells.Close()
					lifecycleDone <- nil
					return
				}
				lifecycleDone <- shells.ResetTopic(ctx, shellTestScope.Key, func(ctx context.Context) error {
					if tc.name == "failed reset" {
						return resetFailure
					}
					return store.ResetContext(ctx, shellTestScope.Key)
				})
			}()
			lifecycleErr := waitShellTest(t, ctx, lifecycleDone)
			if tc.name == "failed reset" {
				require.ErrorIs(t, lifecycleErr, resetFailure)
			} else {
				require.NoError(t, lifecycleErr)
			}
			close(release)
			require.ErrorContains(t, waitShellTest(t, ctx, stale), tc.launchError)
			_, err := os.Stat(filepath.Join(workspace, "stale-marker"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestManagedShellServiceCancellationBeforeSpawn(t *testing.T) {
	for _, checkpoint := range []string{"generation read", "activity callback"} {
		t.Run(checkpoint, func(t *testing.T) {
			validation, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store := openShellTestStore(t, t.TempDir())
			// A live tool context is intentional. The service check must be independent.
			lifetime, stop := context.WithCancel(t.Context())
			defer stop()
			probe := shellLaunchValidationStore{shellTestStore: store, afterGeneration: func() {
				if checkpoint == "generation read" {
					stop()
				}
			}}
			shells := newTestBackgroundShells(t, lifetime, probe, filepath.Join(t.TempDir(), "missing"))
			ctx := WithActivitySink(validation, func(name, _ string) {
				if checkpoint == "activity callback" && name == execShellDefinition.Name {
					stop()
					// This also checks that the activity callback does not hold
					// the lifecycle lock.
					closed := make(chan struct{})
					go func() {
						shells.Close()
						close(closed)
					}()
					waitShellTest(t, validation, closed)
				}
			})
			out, err := shells.execute(store.sessionContext(ctx, shellTestScope.Key), shellTestScope, func() bool { return true }, ShellArgs{
				Command: "printf fixture", Description: "fixture",
			})
			require.ErrorContains(t, err, "service is stopping")
			require.Nil(t, out)
			shells.Close()
			require.Empty(t, shells.foreground)
		})
	}
}

type shellRunningWriteProbe struct {
	*shellTestStore
	writing chan struct{}
	release <-chan struct{}
}

func (s shellRunningWriteProbe) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	if job.State == conversation.ShellRunning {
		close(s.writing)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.shellTestStore.SaveShellJob(ctx, scope, job)
}

func TestManagedShellCleanupWhileRunningWriteBlocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := openShellTestStore(t, t.TempDir())
	writing, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	shells := newTestBackgroundShells(t, t.Context(), shellRunningWriteProbe{shellTestStore: store, writing: writing, release: release}, t.TempDir())
	process := newHandoffFixtureProcess()
	job := manageTestShell(shells, "fixture", process)
	threshold := make(chan time.Time, 1)
	changed := make(chan struct{}, 1)
	threshold <- time.Time{}
	changed <- struct{}{}
	out, err := shells.awaitHandoff(ctx, func() bool { return true }, job, changed, threshold)
	require.NoError(t, err)
	started := out.(shellStartResult)
	waitShellTest(t, ctx, writing)
	close(process.exit)
	close(process.drain)
	require.True(t, waitShellTest(t, ctx, process.reaped))
	waitShellTest(t, ctx, job.cleaned)
	current, err := store.ReadShellJob(ctx, shellTestScope, started.ID)
	require.NoError(t, err)
	require.Equal(t, conversation.ShellRunning, current.State)
	unblock()
	waitShellTest(t, ctx, job.done)
	events, err := store.claimExits(ctx, shellTestScope, 2)
	require.NoError(t, err)
	require.Equal(t, []conversation.ShellCompletion{{ID: started.ID, Name: "fixture", State: conversation.ShellExited, ExitCode: 7}}, events)
}

func TestShellHandoffBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exited   bool
		revoked  bool
		canceled bool
		stale    bool
		wantErr  string
	}{
		{name: "exit already observed while output drains", exited: true},
		{name: "authorization revoked while waiting", revoked: true, wantErr: "execution is unavailable"},
		{name: "canceled before threshold", canceled: true, wantErr: "context canceled"},
		{name: "generation changed at handoff", stale: true, wantErr: "session has changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			store := openShellTestStore(t, t.TempDir())
			shells := newTestBackgroundShells(t, t.Context(), store, t.TempDir())
			process := newHandoffFixtureProcess()
			if tc.exited {
				close(process.exit)
			}
			if tc.stale {
				require.NoError(t, store.ResetContext(ctx, shellTestScope.Key))
			}
			job := manageTestShell(shells, "fixture", process)
			threshold := make(chan time.Time, 1)
			type result struct {
				value any
				err   error
			}
			outcome := make(chan result, 1)
			go func() {
				value, err := shells.awaitHandoff(ctx, func() bool { return !tc.revoked }, job, nil, threshold)
				outcome <- result{value, err}
			}()
			waitShellTest(t, ctx, process.waiting)
			if tc.canceled {
				cancel()
			} else {
				threshold <- time.Time{}
			}
			if tc.wantErr == "" {
				waitShellTest(t, ctx, process.checked)
				close(process.drain)
			}
			resultCtx, stopResult := context.WithTimeout(t.Context(), 5*time.Second)
			defer stopResult()
			got := waitShellTest(t, resultCtx, outcome)
			if tc.wantErr == "" {
				require.NoError(t, got.err)
				require.Equal(t, shellResult{ExitCode: 7, Stdout: "fixture"}, got.value)
			} else {
				require.ErrorContains(t, got.err, tc.wantErr)
				require.Nil(t, got.value)
				select {
				case <-process.stopped:
				default:
					t.Error("failed handoff returned before stopping the process")
				}
			}
			require.Equal(t, tc.wantErr != "", waitShellTest(t, resultCtx, process.reaped))
			events, err := store.claimExits(t.Context(), shellTestScope, 2)
			require.NoError(t, err)
			require.Empty(t, events)
		})
	}
}

func TestShellExitDuringAdmissionQueuesStartupFirst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := openShellTestStore(t, t.TempDir())
	process := newHandoffFixtureProcess()
	probe := shellAdmissionProbe{shellTestStore: store, admitted: func() {
		close(process.exit)
		close(process.drain)
	}}
	wake := make(chan conversation.Key, 2)
	shells := NewScopedBackgroundShells(ctx, probe, []int64{shellTestScope.ChatID}, false, t.TempDir(), zap.NewNop(), func(key conversation.Key) {
		wake <- key
	})
	t.Cleanup(shells.Close)
	var activity []string
	var premature []conversation.ShellCompletion
	var claimErr error
	turn := WithActivitySink(ctx, func(name, detail string) {
		activity = append(activity, name+" "+detail)
		premature, claimErr = store.claimExits(ctx, shellTestScope, 2)
	})
	job := manageTestShell(shells, "执行合成任务", process)
	threshold := make(chan time.Time, 1)
	threshold <- time.Time{}
	value, err := shells.awaitHandoff(turn, func() bool { return true }, job, nil, threshold)
	require.NoError(t, err)
	started := value.(shellStartResult)
	require.NoError(t, claimErr)
	require.Empty(t, premature)
	require.Equal(t, []string{"shell_handoff 执行合成任务"}, activity)
	require.Equal(t, shellTestScope.Key, waitShellTest(t, ctx, wake))
	shells.Close()
	events, err := store.claimExits(ctx, shellTestScope, 2)
	require.NoError(t, err)
	require.Equal(t, []conversation.ShellCompletion{{ID: started.ID, Name: "执行合成任务", State: conversation.ShellExited, ExitCode: 7}}, events)
	require.Empty(t, wake)
	require.True(t, <-process.reaped)
}

type shellAdmissionProbe struct {
	*shellTestStore
	admitted func()
}

func (s shellAdmissionProbe) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id, name string) (bool, error) {
	created, err := s.shellTestStore.CreateShellJob(ctx, scope, id, name)
	if created && err == nil {
		s.admitted()
	}
	return created, err
}

func TestBackgroundShellAdmission(t *testing.T) {
	t.Run("launch failure has no job", func(t *testing.T) {
		store := openShellTestStore(t, t.TempDir())
		shells := newTestBackgroundShells(t, t.Context(), store, filepath.Join(t.TempDir(), "missing"))
		out, err := shells.execute(store.sessionContext(t.Context(), shellTestScope.Key), shellTestScope, func() bool { return true }, ShellArgs{
			Command: "printf start", Description: "fixture",
		})
		require.ErrorContains(t, err, "start shell")
		require.Nil(t, out)
	})
	t.Run("global running job cap across chats and failed reset", func(t *testing.T) {
		ctx := t.Context()
		store := openShellTestStore(t, t.TempDir())
		other := shellTestScope
		other.ChatID--
		store.bind(t, other.Key)
		shells := NewScopedBackgroundShells(WithShellHandoffDelayForTest(ctx, 0), store, []int64{shellTestScope.ChatID, other.ChatID}, false, shellTestWorkspace(t), zap.NewNop(), nil)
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
			got, err := startTestShell(store, shells, ctx, shellTestScope, "exec sleep 30", "fixture")
			if err != nil || got.State != conversation.ShellRunning {
				t.Fatalf("start = %+v, %v", got, err)
			}
			existing = got.ID
		}
		if got, err := startTestShell(store, shells, ctx, other, "printf blocked", "fixture"); err == nil || got.ID != "" {
			t.Fatalf("start above limit = %+v, %v", got, err)
		}
		if _, _, err := shells.status(ctx, other, existing); !errors.Is(err, conversation.ErrShellJobNotFound) {
			t.Fatalf("cross-chat job lookup error = %v", err)
		}
		failed := errors.New("fixture reset error")
		if err := shells.ResetTopic(ctx, shellTestScope.Key, func(context.Context) error { return failed }); err != failed {
			t.Fatalf("reset returned %v", err)
		}
		if got, _, err := shells.status(ctx, shellTestScope, existing); err != nil || got.State != conversation.ShellRunning {
			t.Fatalf("job after failed reset = %+v, %v", got, err)
		}
		require.NoError(t, shells.ResetTopic(ctx, shellTestScope.Key, func(ctx context.Context) error {
			return store.ResetContext(ctx, shellTestScope.Key)
		}))
		newScope := shellTestScope
		newScope.Generation++
		if got, err := startTestShell(store, shells, ctx, shellTestScope, "printf stale", "fixture"); err == nil || got.ID != "" {
			t.Fatalf("start in stale session = %+v, %v", got, err)
		}
		if got, err := startTestShell(store, shells, ctx, newScope, "exit 0", "fixture"); err != nil || got.State != conversation.ShellRunning {
			t.Fatalf("start after reset = %+v, %v", got, err)
		}
	})
}

// Keep even short-lived fixtures running until the startup activity is recorded.
func startTestShell(store *shellTestStore, shells *BackgroundShells, ctx context.Context, scope conversation.ShellJobScope, command, description string) (shellStartResult, error) {
	gate := "gate-" + rand.Text()
	var gateErr error
	ctx = WithActivitySink(ctx, func(name, _ string) {
		if name == activityShellHandoff {
			gateErr = os.WriteFile(filepath.Join(shells.workspace, gate), nil, 0600)
		}
	})
	// Remove the gate from the child after it opens it. The parent leaves a
	// successful handoff's gate in place until the child sees it.
	value, err := shells.execute(store.sessionContext(ctx, scope.Key), scope, func() bool { return true }, ShellArgs{
		Command:     fmt.Sprintf("while [[ ! -e %s ]]; do sleep .01; done; rm -f %s; %s", gate, gate, command),
		Description: description,
	})
	if err != nil {
		return shellStartResult{}, err
	}
	if gateErr != nil {
		return shellStartResult{}, gateErr
	}
	return value.(shellStartResult), nil
}

type shellLifecycleStore struct {
	shellJobs
	afterCreate  func(string)
	beforeFinish func(conversation.ShellJob)
}

func (s shellLifecycleStore) CreateShellJob(ctx context.Context, scope conversation.ShellJobScope, id, name string) (bool, error) {
	created, err := s.shellJobs.CreateShellJob(ctx, scope, id, name)
	if created && s.afterCreate != nil {
		s.afterCreate(id)
	}
	return created, err
}

func (s shellLifecycleStore) RecordShellExit(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) (bool, error) {
	if scope == shellTestScope && s.beforeFinish != nil {
		s.beforeFinish(job)
	}
	return s.shellJobs.RecordShellExit(ctx, scope, job)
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
		store := openShellTestStore(t, t.TempDir())
		workspace := shellTestWorkspace(t)
		lifetime, cancel := context.WithCancel(ctx)
		defer cancel()
		reserved, release := make(chan string, 1), make(chan struct{})
		delayed := shellLifecycleStore{shellJobs: store, afterCreate: func(id string) {
			reserved <- id
			select {
			case <-release:
			case <-ctx.Done():
			}
		}}
		shells := newTestBackgroundShells(t, lifetime, delayed, workspace)
		started := make(chan error, 1)
		go func() {
			_, err := startTestShell(store, shells, ctx, shellTestScope, "printf forbidden > ran", "fixture")
			started <- err
		}()
		reservedID := waitShellTest(t, ctx, reserved)
		cancel()
		close(release)
		require.ErrorContains(t, waitShellTest(t, ctx, started), "shell handoff canceled")
		shells.Close()
		job, err := store.ReadShellJob(ctx, shellTestScope, reservedID)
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
		store := openShellTestStore(t, t.TempDir())
		completed, release := make(chan conversation.ShellJob, 1), make(chan struct{})
		delayed := shellLifecycleStore{shellJobs: store, beforeFinish: func(job conversation.ShellJob) {
			completed <- job
			select {
			case <-release:
			case <-ctx.Done():
			}
		}}
		shells := newTestBackgroundShells(t, ctx, delayed, shellTestWorkspace(t))
		if _, err := startTestShell(store, shells, ctx, shellTestScope, "exit 19", "fixture"); err != nil {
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
		if _, err := startTestShell(store, shells, ctx, newScope, "exit 0", "fixture"); err == nil || !strings.Contains(err.Error(), "resetting") {
			t.Fatalf("start while reset was draining = %v", err)
		}
		otherScope := shellTestScope
		otherScope.ThreadID++
		store.bind(t, otherScope.Key)
		other, err := startTestShell(store, shells, ctx, otherScope, "exec sleep 30", "fixture")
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
	path := t.TempDir()
	workspace := shellTestWorkspace(t)
	store := openShellTestStore(t, path)
	lifetime, stop := context.WithCancel(ctx)
	defer stop()
	shells := newTestBackgroundShells(t, lifetime, store, workspace)
	running, err := startTestShell(store, shells, ctx, shellTestScope, "printf once >> launches; printf partial; exec sleep 30", "fixture")
	if err != nil || running.State != conversation.ShellRunning {
		t.Fatalf("running start = %+v, %v", running, err)
	}
	exited, err := startTestShell(store, shells, ctx, shellTestScope, "printf completed; exit 0", "fixture")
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
	require.NoError(t, store.database.Close())
	reopened := openShellTestStore(t, path)
	current := newTestBackgroundShells(t, ctx, reopened, workspace)
	set := ForTurn(current.WithTools(ctx, shellTestScope, nil), nil)
	interrupted := shellToolCall[conversation.ShellJob](t, ctx, set, "query_command", map[string]string{"id": running.ID})
	if interrupted.State != conversation.ShellInterruptedRestart || interrupted.ExitCode != nil || interrupted.Stdout != "partial" {
		t.Fatalf("interrupted job = %+v", interrupted)
	}
	finished := shellToolCall[conversation.ShellJob](t, ctx, set, "query_command", map[string]string{"id": exited.ID})
	if finished.State != conversation.ShellExited || finished.ExitCode == nil || *finished.ExitCode != 0 || finished.Stdout != "completed" {
		t.Fatalf("finished job = %+v", finished)
	}
	if launches, err := os.ReadFile(filepath.Join(workspace, "launches")); err != nil || string(launches) != "once" {
		t.Fatalf("launches = %q, %v", launches, err)
	}
}

func TestBackgroundShellAbruptRestart(t *testing.T) {
	if path := os.Getenv("FLASHCLAW_SHELL_CRASH_DIR"); path != "" {
		store := openShellTestStore(t, path)
		shells := newTestBackgroundShells(t, t.Context(), store, os.Getenv("FLASHCLAW_SHELL_CRASH_WORKSPACE"))
		job, err := startTestShell(store, shells, t.Context(), shellTestScope, "printf once >> launches; sleep 60 & printf '%s\n' \"$!\"; wait", "fixture")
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
	path := t.TempDir()
	fixture := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBackgroundShellAbruptRestart$")
	fixture.Env = append(os.Environ(), "FLASHCLAW_SHELL_CRASH_DIR="+path, "FLASHCLAW_SHELL_CRASH_WORKSPACE="+workspace)
	fixture.Stderr = os.Stderr
	pipe, err := fixture.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, fixture.Start())
	defer func() { _ = fixture.Process.Kill(); _ = fixture.Wait() }()
	r := bufio.NewScanner(pipe)
	if !r.Scan() || !generatedid.Valid(generatedid.Job, r.Text()) {
		t.Fatalf("crash fixture job ID = %q, %v", r.Text(), r.Err())
	}
	jobID := r.Text()
	database, _ := storetest.Open(t, path)
	identity := storetest.TelegramIdentity(shellTestScope.Key)
	scope, err := database.Lookup(ctx, identity, func(_ context.Context, candidate sqlite.Identity) error {
		if candidate != identity {
			return sqlite.ErrNotFound
		}
		return nil
	})
	require.NoError(t, err)
	before, err := database.ReadJob(ctx, scope, jobID)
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
	require.NoError(t, database.Close())
	reopened := openShellTestStore(t, path)
	after := newTestBackgroundShells(t, ctx, reopened, workspace)
	status, _, err := after.status(ctx, shellTestScope, jobID)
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

func TestQueryShellWakesOnScopedExitWithoutClaiming(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	store := openShellTestStore(t, t.TempDir())
	foreign := shellTestScope
	foreign.ThreadID++
	store.bind(t, foreign.Key)
	wakeEntered, releaseWake := make(chan struct{}), make(chan struct{})
	shells := NewScopedBackgroundShells(t.Context(), store, []int64{shellTestScope.ChatID}, false, t.TempDir(), zap.NewNop(), func(key conversation.Key) {
		if key == shellTestScope.Key {
			select {
			case <-wakeEntered:
			default:
				close(wakeEntered)
			}
			<-releaseWake
		}
	})
	t.Cleanup(shells.Close)
	defer close(releaseWake)

	start := func(scope conversation.ShellJobScope) (string, *activeShellJob, *handoffFixtureProcess) {
		t.Helper()
		process := newHandoffFixtureProcess()
		shells.mu.Lock()
		job := shells.manage(scope, "fixture", process)
		shells.mu.Unlock()
		threshold := make(chan time.Time)
		close(threshold)
		result, err := shells.awaitHandoff(ctx, func() bool { return true }, job, nil, threshold)
		require.NoError(t, err)
		return result.(shellStartResult).ID, job, process
	}
	id, _, running := start(shellTestScope)
	otherID, _, other := start(shellTestScope)
	newID, _, next := start(shellTestScope)
	foreignID, foreignJob, foreignProcess := start(foreign)

	observing := make(chan struct{}, 1)
	turn := WithTelegramWait(ctx, func(ctx context.Context) WaitReason {
		select {
		case observing <- struct{}{}:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ""
	})
	args := fmt.Sprintf(`{"id":%q}`, id)
	result := make(chan string, 1)
	set := ForTurn(shells.WithTools(turn, shellTestScope, nil), nil)
	startQuery := func(set *TurnTools) {
		go func() { result <- set.Execute(ctx, "query_command", args).Output }()
	}
	waitForObserver := func() {
		t.Helper()
		select {
		case <-observing:
		case output := <-result:
			t.Fatalf("already observed exit woke query again: %s", output)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	startQuery(set)
	waitForObserver()

	close(foreignProcess.drain)
	waitShellTest(t, ctx, foreignJob.done)
	select {
	case output := <-result:
		t.Fatalf("another topic woke query: %s", output)
	case <-time.After(50 * time.Millisecond):
	}

	close(other.drain)
	waitShellTest(t, ctx, wakeEntered)
	checkRunning := func(output string) {
		t.Helper()
		var got conversation.ShellJob
		require.NoError(t, json.Unmarshal([]byte(output), &got))
		require.Equal(t, id, got.ID)
		require.Equal(t, conversation.ShellRunning, got.State)
		require.Equal(t, "fixture", got.Stdout)
		require.Nil(t, got.ExitCode)
		select {
		case <-running.stopped:
			t.Fatal("query stopped the running job")
		default:
		}
	}
	checkRunning(waitShellTest(t, ctx, result))
	// Neither the live signal nor its still-unclaimed row can wake the same turn again.
	startQuery(set)
	waitForObserver()
	close(next.drain)
	checkRunning(waitShellTest(t, ctx, result))

	// A new turn can observe queued exits, and seen queue heads do not hide later exits.
	fresh := ForTurn(shells.WithTools(turn, shellTestScope, nil), nil)
	checkRunning(fresh.Execute(ctx, "query_command", args).Output)
	checkRunning(fresh.Execute(ctx, "query_command", args).Output)

	startQuery(fresh)
	waitForObserver()
	close(running.drain)
	var exited conversation.ShellJob
	require.NoError(t, json.Unmarshal([]byte(waitShellTest(t, ctx, result)), &exited))
	require.Equal(t, id, exited.ID)
	require.Equal(t, conversation.ShellExited, exited.State)

	events, err := store.claimExits(ctx, shellTestScope, 3)
	require.NoError(t, err)
	require.ElementsMatch(t, []conversation.ShellCompletion{
		{ID: otherID, Name: "fixture", State: conversation.ShellExited, ExitCode: 7},
		{ID: newID, Name: "fixture", State: conversation.ShellExited, ExitCode: 7},
		{ID: id, Name: "fixture", State: conversation.ShellExited, ExitCode: 7},
	}, events)
	events, err = store.claimExits(ctx, shellTestScope, 3)
	require.NoError(t, err)
	require.Empty(t, events)
	events, err = store.claimExits(ctx, foreign, 2)
	require.NoError(t, err)
	require.Equal(t, []conversation.ShellCompletion{{ID: foreignID, Name: "fixture", State: conversation.ShellExited, ExitCode: 7}}, events)
	shells.mu.Lock()
	watches := len(shells.queryWakes)
	shells.mu.Unlock()
	require.Zero(t, watches)
}

func TestShellQueryWaitOnlyResumesWinningInput(t *testing.T) {
	for _, shellWins := range []bool{false, true} {
		name := "timer"
		if shellWins {
			name = "exit"
		}
		t.Run(name, func(t *testing.T) {
			shells := newBackgroundShells(t.Context(), new(sqlite.ChannelJobs), "", zap.NewNop(), nil)
			jobDone, observing := make(chan struct{}), make(chan context.Context, 1)
			releaseObserver := make(chan struct{})
			defer close(releaseObserver)
			var resumed []WaitReason
			turn := WithFeishuWait(t.Context(), true, func(context.Context) WaitReason {
				t.Error("query_command used the explicit wait callback")
				return ""
			}, func(ctx context.Context) WaitReason {
				observing <- ctx
				if shellWins {
					select {
					case <-ctx.Done():
					case <-releaseObserver:
					}
				}
				return WaitTicker
			}, func(reason WaitReason) {
				resumed = append(resumed, reason)
			})
			type result struct {
				job conversation.ShellJob
				err error
			}
			output := make(chan result, 1)
			go func() {
				job, err := shells.queryWithStatus(turn, shellTestScope, make(shellExitWakes), func(ctx context.Context) (conversation.ShellJob, <-chan struct{}, error) {
					return conversation.ShellJob{State: conversation.ShellRunning, Stdout: "fixture"}, jobDone, ctx.Err()
				})
				output <- result{job, err}
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			waitShellTest(t, ctx, observing)
			if shellWins {
				close(jobDone)
			}
			got := waitShellTest(t, ctx, output)
			require.NoError(t, got.err)
			require.Equal(t, "fixture", got.job.Stdout)
			if shellWins {
				require.Empty(t, resumed)
			} else {
				require.Equal(t, []WaitReason{WaitTicker}, resumed)
			}
		})
	}
}

func TestShellQueryTimeoutReturnsLatestSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		shells := newBackgroundShells(ctx, new(sqlite.ChannelJobs), "", zap.NewNop(), nil)
		done := make(chan struct{})
		read := 0
		start := time.Now()
		job, err := shells.queryWithStatus(ctx, shellTestScope, make(shellExitWakes), func(ctx context.Context) (conversation.ShellJob, <-chan struct{}, error) {
			read++
			return conversation.ShellJob{
				State:  conversation.ShellRunning,
				Stdout: strconv.Itoa(read),
			}, done, ctx.Err()
		})
		require.NoError(t, err)
		require.Equal(t, 30*time.Second, time.Since(start))
		require.Equal(t, conversation.ShellRunning, job.State)
		require.Equal(t, "2", job.Stdout)
	})
}

type failedExitFixture struct{ *shellTestStore }

func (*failedExitFixture) RecordShellExit(context.Context, conversation.ShellJobScope, conversation.ShellJob) (bool, error) {
	return false, errors.New("synthetic final write failure")
}

func TestBackgroundShellFileLogDistinguishesExecutionFromFailedPersistence(t *testing.T) {
	workspace := shellTestWorkspace(t)
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(t.Context(), dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, daily.Close()) }()
	ctx := servicelog.WithLogger(t.Context(), daily.Logger())
	store := &failedExitFixture{openShellTestStore(t, t.TempDir())}
	shells := NewScopedBackgroundShells(WithShellHandoffDelayForTest(ctx, 0), store, []int64{shellTestScope.ChatID}, false, workspace, daily.Logger(), func(conversation.Key) {
		t.Error("failed persistence must not wake the transport")
	})
	defer shells.Close()
	turn := store.sessionContext(shells.WithTools(WithTelegramTurn(ctx), shellTestScope, func() bool { return true }), shellTestScope.Key)
	job := shellToolCall[shellStartResult](t, turn, ForTurn(turn, nil), "exec_command", ShellArgs{
		Command: `while [[ ! -e release ]]; do sleep .01; done; exit 23`, Description: "Synthetic write failure",
	})
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0600))
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	var log []byte
	shellFixtureWait(t, func() bool {
		log, err = os.ReadFile(paths[0])
		require.NoError(t, err)
		return strings.Contains(string(log), `"msg":"background shell result persistence finished"`)
	})
	var stages []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
		var row struct {
			Message  string `json:"msg"`
			ID       string `json:"job_id"`
			Outcome  string `json:"outcome"`
			ExitCode *int   `json:"exit_code"`
			Error    string `json:"error"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.ID != job.ID {
			continue
		}
		switch row.Message {
		case "shell process started", "shell job handed to background":
			stages = append(stages, row.Message)
		case "background shell process finished", "background shell result persistence finished":
			stages = append(stages, row.Message)
			require.NotNil(t, row.ExitCode)
			require.Equal(t, 23, *row.ExitCode)
			if row.Message == "background shell result persistence finished" {
				require.Equal(t, "failed", row.Outcome)
				require.Equal(t, "synthetic final write failure", row.Error)
			}
		}
	}
	require.Equal(t, []string{"shell process started", "shell job handed to background", "background shell process finished", "background shell result persistence finished"}, stages)
	require.NotContains(t, string(log), "shell completion delivery acknowledged")
}

func TestQueryShellLatestLinesOnBothChannels(t *testing.T) {
	for _, channel := range []string{"telegram", "feishu"} {
		t.Run(channel, func(t *testing.T) {
			ctx := WithShellQueryWaitForTest(t.Context(), 0)
			workspace := shellTestWorkspace(t)
			store := openShellTestStore(t, t.TempDir())
			scope := shellTestScope
			var chats []int64
			feishu := channel == "feishu"
			if feishu {
				scope = conversation.ShellJobScope{ThreadID: -42}
				store.bind(t, scope.Key)
			} else {
				chats = []int64{scope.ChatID}
			}
			shells := NewScopedBackgroundShells(WithShellHandoffDelayForTest(ctx, 0), store, chats, feishu, workspace, zap.NewNop(), nil)
			defer shells.Close()
			allowed := func() bool { return true }
			turn := store.sessionContext(ctx, scope.Key)
			if feishu {
				turn = shells.WithFeishuExecution(turn, scope, allowed, func(context.Context) error { return nil })
				turn = shells.WithFeishuLiveShellQuery(turn, scope, func(context.Context) bool { return true },
					func(ctx context.Context, id string) (conversation.ShellJob, error) {
						return store.ReadShellJob(ctx, scope, id)
					})
			} else {
				turn = shells.WithTools(WithTelegramTurn(turn), scope, allowed)
			}
			set := ForTurn(turn, nil)
			var shellDescription string
			for _, def := range set.Definitions() {
				if def.Name == "exec_command" {
					shellDescription = def.Description
				}
			}
			require.Contains(t, shellDescription, "requested by the user or needed to complete an already authorized task")
			require.Contains(t, shellDescription, "query_command")
			require.Equal(t, feishu, strings.Contains(shellDescription, "in this Feishu session"))
			started := shellToolCall[shellStartResult](t, turn, set, "exec_command", ShellArgs{
				Description: "Synthetic latest lines", Command: fmt.Sprintf(`
				while [[ ! -e stdout ]]; do sleep .02; done
				printf '%%0*d\n已完成 92%%%%' %d 0
				while [[ ! -e stderr ]]; do sleep .02; done
				printf '10%%%%\r20%%%%\r30%%%%\r\n\r\n' >&2
				while [[ ! -e exit ]]; do sleep .02; done
				`, maxShellOutputBytes+1),
			})
			require.Equal(t, conversation.ShellRunning, started.State)
			query := func() map[string]json.RawMessage {
				return shellToolCall[map[string]json.RawMessage](t, turn, set, "query_command", map[string]string{"id": started.ID})
			}
			initial := query()
			require.Equal(t, `"running"`, string(initial["state"]))
			require.Equal(t, `null`, string(initial["stdout_last_line"]))
			require.Equal(t, `null`, string(initial["stderr_last_line"]))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, "stdout"), nil, 0600))
			shellFixtureWait(t, func() bool {
				got := query()
				if string(got["stdout_last_line"]) != `"已完成 92%"` {
					return false
				}
				require.Equal(t, `"running"`, string(got["state"]))
				require.Equal(t, `null`, string(got["stderr_last_line"]))
				require.Equal(t, "true", string(got["truncated"]))
				require.Equal(t, `"`+strings.Repeat("0", maxShellOutputBytes)+`"`, string(got["stdout"]))
				return true
			})
			require.NoError(t, os.WriteFile(filepath.Join(workspace, "stderr"), nil, 0600))
			shellFixtureWait(t, func() bool { return string(query()["stderr_last_line"]) == `"30%"` })
			last := query()
			require.Equal(t, `"已完成 92%"`, string(last["stdout_last_line"]))
			require.Equal(t, `"30%"`, string(last["stderr_last_line"]))
			require.Equal(t, last, query())
			require.NoError(t, os.WriteFile(filepath.Join(workspace, "exit"), nil, 0600))
			shellFixtureWait(t, func() bool {
				got := query()
				if string(got["state"]) == `"running"` {
					return false
				}
				require.Equal(t, `"exited"`, string(got["state"]))
				require.NotContains(t, got, "stdout_last_line")
				require.NotContains(t, got, "stderr_last_line")
				return true
			})
		})
	}
}

type blockedShellOutputStore struct {
	*shellTestStore
	release     <-chan struct{}
	markWriting func()
}

func (s *blockedShellOutputStore) SaveShellJob(ctx context.Context, scope conversation.ShellJobScope, job conversation.ShellJob) error {
	if job.State == conversation.ShellRunning {
		s.markWriting()
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.shellTestStore.SaveShellJob(ctx, scope, job)
}

func TestBackgroundShellExitObservedBeforeBlockedOutputWrite(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	workspace := shellTestWorkspace(t)
	dir := filepath.Join(t.TempDir(), "log")
	daily, err := servicelog.Open(ctx, dir, zap.NewNop(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, daily.Close()) }()
	writing, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	store := &blockedShellOutputStore{shellTestStore: openShellTestStore(t, t.TempDir()), release: release,
		markWriting: sync.OnceFunc(func() { close(writing) })}
	shells := NewScopedBackgroundShells(ctx, store, []int64{shellTestScope.ChatID}, false, workspace, daily.Logger(), nil)
	defer shells.Close()
	defer unblock()
	changed := make(chan struct{}, 1)
	allowed := func() bool { return true }
	job, err := shells.launch(store.sessionContext(ctx, shellTestScope.Key), shellTestScope, allowed,
		`printf fixture; while [[ ! -e release ]]; do sleep .01; done; exit 23`, "Synthetic delayed write", changed)
	require.NoError(t, err)
	threshold := make(chan time.Time)
	close(threshold)
	_, err = shells.awaitHandoff(ctx, allowed, job, changed, threshold)
	require.NoError(t, err)
	waitShellTest(t, ctx, writing)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "release"), nil, 0600))
	waitShellTest(t, ctx, job.process.exited())
	beforeWriteRelease := time.Now()
	unblock()
	waitShellTest(t, ctx, job.done)
	paths, err := filepath.Glob(filepath.Join(dir, "*.log"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	log, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var observed, persisted time.Time
	for line := range strings.SplitSeq(strings.TrimSpace(string(log)), "\n") {
		var row struct {
			Message        string    `json:"msg"`
			ID             string    `json:"job_id"`
			ExitObservedAt time.Time `json:"exit_observed_at"`
			Time           time.Time `json:"ts"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		if row.ID != job.id {
			continue
		}
		switch row.Message {
		case "background shell process finished":
			observed = row.ExitObservedAt
		case "background shell result persistence finished":
			persisted = row.Time
		}
	}
	require.False(t, observed.IsZero())
	require.False(t, persisted.IsZero())
	require.True(t, observed.Before(beforeWriteRelease) || observed.Equal(beforeWriteRelease))
	require.True(t, persisted.After(beforeWriteRelease) || persisted.Equal(beforeWriteRelease))
}
