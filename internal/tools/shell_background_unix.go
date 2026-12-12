//go:build unix

package tools

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"flashclaw/internal/conversation"
)

type guardedShell struct {
	cmd, guard *exec.Cmd
	liveness   *os.File
	exit       chan struct{}
	readers    [2]*os.File
	drained    chan error
	stopOnce   sync.Once
	stdout     shellOutput
	stderr     shellOutput
}

func startGuardedShell(workspace, command, sessionID string, changed chan<- struct{}, check func() error) (backgroundProcess, error) {
	process, err := openGuardedShell(workspace, command, sessionID, changed, check, 0, true)
	if err != nil {
		return nil, err
	}
	return process, nil
}

func openGuardedShell(workspace, command, sessionID string, changed chan<- struct{}, check func() error, lookahead int, captureLastLines bool) (*guardedShell, error) {
	var readers, writers [2]*os.File
	started := false
	defer func() {
		for _, writer := range writers {
			if writer != nil {
				_ = writer.Close()
			}
		}
		if !started {
			for _, reader := range readers {
				if reader != nil {
					_ = reader.Close()
				}
			}
		}
	}()
	for i := range readers {
		var err error
		readers[i], writers[i], err = os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("create shell output pipe: %w", err)
		}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create shell liveness pipe: %w", err)
	}
	defer reader.Close()
	// The guard leads the command's group and watches a close-on-exec pipe
	// owned by the service. EOF also stops the group after an abrupt exit.
	guard := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", `IFS= read -r unused || kill -KILL -- "-$$"`)
	guard.Env = []string{}
	guard.Stdin = reader
	guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := check(); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := guard.Start(); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("start shell guard: %w", err)
	}

	cmd := newShellCommand(workspace, command, sessionID)
	cmd.SysProcAttr.Pgid = guard.Process.Pid
	p := &guardedShell{
		cmd: cmd, guard: guard, liveness: writer, exit: make(chan struct{}),
		readers: readers, drained: make(chan error, len(readers)),
	}
	p.stdout.changed, p.stderr.changed = changed, changed
	p.stdout.lookahead, p.stderr.lookahead = lookahead, lookahead
	if captureLastLines {
		p.stdout.tail, p.stderr.tail = new(shellLastLine), new(shellLastLine)
	}
	cmd.Stdout, cmd.Stderr = writers[0], writers[1]
	if err := check(); err != nil {
		p.reapGuard(true)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		p.stop()
		_ = guard.Wait()
		return nil, fmt.Errorf("start shell: %w", err)
	}
	started = true
	go p.capture(readers[0], &p.stdout)
	go p.capture(readers[1], &p.stderr)
	return p, nil
}

func (p *guardedShell) capture(reader *os.File, output *shellOutput) {
	_, err := io.Copy(output, reader)
	p.drained <- err
}

func (p *guardedShell) exited() <-chan struct{} {
	return p.exit
}

func (p *guardedShell) drain() error {
	timer := time.NewTimer(p.cmd.WaitDelay)
	defer timer.Stop()
	var err error
	for remaining := len(p.readers); remaining > 0; remaining-- {
		select {
		case copyErr := <-p.drained:
			if err == nil {
				err = copyErr
			}
		case <-timer.C:
			for _, reader := range p.readers {
				_ = reader.Close()
			}
			for range remaining {
				<-p.drained //nolint:errcheck // Join captures after forcibly closing the pipes. The timeout takes precedence over copy errors.
			}
			return exec.ErrWaitDelay
		}
	}
	for _, reader := range p.readers {
		_ = reader.Close()
	}
	return err
}

func (p *guardedShell) stop() {
	p.stopOnce.Do(func() {
		// The group leader's PID stays reserved until the owner reaps the guard.
		_ = syscall.Kill(-p.guard.Process.Pid, syscall.SIGKILL)
		// Keep the command itself under management if it changes groups.
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.liveness.Close()
	})
}

func (p *guardedShell) output() conversation.ShellJobOutput {
	stdout, outTruncated := p.stdout.snapshot()
	stderr, errTruncated := p.stderr.snapshot()
	return conversation.ShellJobOutput{Stdout: stdout, Stderr: stderr, Truncated: outTruncated || errTruncated}
}

func (p *guardedShell) liveOutput() (conversation.ShellJobOutput, *conversation.ShellJobLastLines) {
	stdout, outTruncated, outLine := p.stdout.liveSnapshot()
	stderr, errTruncated, errLine := p.stderr.liveSnapshot()
	return conversation.ShellJobOutput{Stdout: stdout, Stderr: stderr, Truncated: outTruncated || errTruncated},
		&conversation.ShellJobLastLines{StdoutLastLine: outLine, StderrLastLine: errLine}
}

// reapGuard is called by the owner after the command waiter returns.
func (p *guardedShell) reapGuard(kill bool) {
	if kill {
		p.stop()
	} else {
		// A synchronous exit preserves the original shell's descendant behavior.
		_, _ = p.liveness.WriteString("\n")
		_ = p.liveness.Close()
	}
	_ = p.guard.Wait()
}

func (p *guardedShell) wait() shellWaitResult {
	err := p.cmd.Wait()
	exitObservedAt := time.Now()
	// Wait observes process exit independently of inherited output pipes.
	close(p.exit)
	drainErr := p.drain()
	job := conversation.ShellJob{State: conversation.ShellWaitFailed, ShellJobOutput: p.output()}
	var exitErr *exec.ExitError
	if err == nil && !errors.Is(drainErr, exec.ErrWaitDelay) {
		err = drainErr
	}
	if err != nil && !errors.As(err, &exitErr) {
		job.Truncated = true
		return shellWaitResult{job: job, exitObservedAt: exitObservedAt, err: fmt.Errorf("wait for shell: %w", err)}
	}
	code := p.cmd.ProcessState.ExitCode()
	job.ExitCode, job.State = &code, conversation.ShellExited
	job.Truncated = job.Truncated || errors.Is(drainErr, exec.ErrWaitDelay)
	return shellWaitResult{job: job, exitObservedAt: exitObservedAt}
}
