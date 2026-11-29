//go:build unix

package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const maxShellOutputBytes = 16 << 10 // per stream

type shellResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

func runShell(ctx context.Context, workspace string, a ShellArgs) (any, error) {
	if strings.TrimSpace(a.Command) == "" {
		return nil, errors.New("command is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var stdout, stderr shellOutput
	cmd := exec.Command("/bin/sh", "-c", a.Command)
	cmd.Dir = workspace
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Don't hang after shell exit if a background process still holds a pipe.
	cmd.WaitDelay = 2 * time.Second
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
		<-done
		return nil, ctx.Err()
	}

	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, fmt.Errorf("wait for shell: %w", err)
	}
	return shellResult{
		ExitCode:  cmd.ProcessState.ExitCode(),
		Stdout:    stdout.buf.String(),
		Stderr:    stderr.buf.String(),
		Truncated: stdout.truncated || stderr.truncated || errors.Is(err, exec.ErrWaitDelay),
	}, nil
}

type shellOutput struct {
	buf       bytes.Buffer
	truncated bool
}

func (o *shellOutput) Write(p []byte) (int, error) {
	n := min(len(p), maxShellOutputBytes-o.buf.Len())
	if n < len(p) {
		o.truncated = true
	}
	_, _ = o.buf.Write(p[:n])
	// Drain everything so reaching the capture limit doesn't break the command.
	return len(p), nil
}
