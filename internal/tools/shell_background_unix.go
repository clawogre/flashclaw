//go:build unix

package tools

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
)

type guardedShell struct {
	cmd, guard *exec.Cmd
	liveness   *os.File
	stopOnce   sync.Once
	stdout     shellOutput
	stderr     shellOutput
}

func startBackgroundProcess(workspace, command string, changed chan<- struct{}) (backgroundProcess, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create shell liveness pipe: %w", err)
	}
	defer reader.Close()
	// The guard leads the command's group and watches a close-on-exec pipe
	// owned by the service. EOF also stops the group after an abrupt exit.
	guard := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", `IFS= read -r unused; kill -KILL -- "-$$"`)
	guard.Env = []string{}
	guard.Stdin = reader
	guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := guard.Start(); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("start shell guard: %w", err)
	}

	cmd := newShellCommand(workspace, command)
	cmd.SysProcAttr.Pgid = guard.Process.Pid
	p := &guardedShell{cmd: cmd, guard: guard, liveness: writer}
	p.stdout.changed, p.stderr.changed = changed, changed
	cmd.Stdout, cmd.Stderr = &p.stdout, &p.stderr
	if err := cmd.Start(); err != nil {
		p.stop()
		_ = guard.Wait()
		return nil, fmt.Errorf("start background shell: %w", err)
	}
	return p, nil
}

func (p *guardedShell) stop() {
	p.stopOnce.Do(func() {
		// The group leader's PID stays reserved until we reap it in wait.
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

func (p *guardedShell) wait() conversation.ShellJob {
	err := p.cmd.Wait()
	p.stop()
	_ = p.guard.Wait()
	result := conversation.ShellJob{State: conversation.ShellWaitFailed, ShellJobOutput: p.output()}
	if p.cmd.ProcessState != nil {
		code := p.cmd.ProcessState.ExitCode()
		result.ExitCode, result.State = &code, conversation.ShellExited
	}
	var exitErr *exec.ExitError
	result.Truncated = result.Truncated || (err != nil && !errors.As(err, &exitErr))
	return result
}
