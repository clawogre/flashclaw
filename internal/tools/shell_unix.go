//go:build unix

package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"flashclaw/internal/conversation"
)

const maxShellOutputBytes = conversation.MaxShellOutputBytes

func runShellCommand(ctx context.Context, workspace, command string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var stdout, stderr shellOutput
	cmd := newShellCommand(workspace, command, "")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start shell: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		// Keep cancellation active while output drains, even if the shell
		// itself already exited. Signal its group so pipelines stop together.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done //nolint:errcheck // Only wait for reaping here; return the cancellation error below.
		return nil, ctx.Err()
	}

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, fmt.Errorf("wait for shell: %w", err)
	}
	out, outTruncated := stdout.snapshot()
	errOut, errTruncated := stderr.snapshot()
	return shellResult{
		ExitCode:  cmd.ProcessState.ExitCode(),
		Stdout:    out,
		Stderr:    errOut,
		Truncated: outTruncated || errTruncated || errors.Is(err, exec.ErrWaitDelay),
	}, nil
}

func newShellCommand(workspace, command, sessionID string) *exec.Cmd {
	cmd := exec.Command("/bin/bash", "-lc", command)
	cmd.Dir = workspace
	const sessionEnv = "FLASHCLAW_SESSION_ID="
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, sessionEnv)
	})
	if sessionID != "" {
		cmd.Env = append(cmd.Env, sessionEnv+sessionID)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Bound the time spent waiting on inherited output pipes after shell exit.
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

type shellOutput struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
	changed   chan<- struct{}
	lookahead int
	tail      *shellLastLine
}

func (o *shellOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tail != nil {
		o.tail.write(p)
	}
	n := min(len(p), maxShellOutputBytes+o.lookahead-o.buf.Len())
	overflow := n < len(p)
	if n != 0 || (overflow && !o.truncated) {
		o.truncated = o.truncated || overflow
		_, _ = o.buf.Write(p[:n])
		select {
		case o.changed <- struct{}{}:
		default:
		}
	}
	// Drain everything so reaching the capture limit doesn't break the command.
	return len(p), nil
}

func (o *shellOutput) snapshot() (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String(), o.truncated
}

func (o *shellOutput) liveSnapshot() (string, bool, *string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var line *string
	if o.tail != nil {
		line = o.tail.snapshot()
	}
	return o.buf.String(), o.truncated, line
}
