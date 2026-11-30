//go:build unix

package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"
)

func runBash(ctx context.Context, workspace, command string, stdout, stderr io.Writer, synchronous bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	cmd := exec.Command("/bin/bash", "-lc", command)
	cmd.Dir = workspace
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Don't hang after shell exit if a background process still holds a pipe.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start shell: %w", err)
	}
	group := -cmd.Process.Pid
	signalGroup := func(sig syscall.Signal) error { return syscall.Kill(group, sig) }
	stableGroup := false
	if synchronous {
		if signal, release := processGroupHandle(cmd.Process.Pid); signal != nil {
			signalGroup, stableGroup = signal, true
			defer release()
		}
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		// Keep cancellation active while output drains, even if the shell
		// itself already exited. Signal its group so pipelines stop together.
		if synchronous && !stableGroup {
			select {
			case <-done:
				return 0, ctx.Err()
			default:
			}
		}
		_ = signalGroup(syscall.SIGKILL)
		<-done
		return 0, ctx.Err()
	}

	if synchronous {
		// A process can survive shell exit even after redirecting both streams.
		// A detached process holding a pipe is detected by WaitDelay instead.
		if probe := signalGroup(0); !errors.Is(probe, syscall.ESRCH) || errors.Is(err, exec.ErrWaitDelay) {
			// A numeric ID is useful for detection, but may have been
			// recycled after Wait. Only a stable handle can clean it up.
			if stableGroup {
				_ = signalGroup(syscall.SIGKILL)
			}
			return 0, ErrShellAsynchronous
		}
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		err = nil
	}
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return 0, fmt.Errorf("wait for shell: %w", err)
	}
	return cmd.ProcessState.ExitCode(), err
}
