package tools

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"unicode/utf8"
)

const maxShellDescriptionChars = 80

const maxShellOutputBytes = 16 << 10 // per stream

type ShellArgs struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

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
	description := strings.TrimSpace(a.Description)
	if description == "" || utf8.RuneCountInString(description) > maxShellDescriptionChars ||
		!utf8.ValidString(a.Description) || strings.ContainsFunc(a.Description, invalidActivityRune) {
		return nil, errors.New("description must be one nonblank line of at most 80 characters without control characters")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reportActivity(ctx, "run_shell", description)
	var stdout, stderr shellOutput
	exitCode, err := runBash(ctx, workspace, a.Command, &stdout, &stderr, false)
	if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		return nil, err
	}
	return shellResult{
		ExitCode: exitCode, Stdout: stdout.buf.String(), Stderr: stderr.buf.String(),
		Truncated: stdout.truncated || stderr.truncated || errors.Is(err, exec.ErrWaitDelay),
	}, nil
}

var ErrShellAsynchronous = errors.New("shell still had processes or open pipes after exit")

type ManagedStepResult struct {
	ExitCode        int
	Stdout          string
	StdoutTruncated bool
}

// RunManagedStep waits for the shell and its pipes, and checks for surviving
// processes in its group. Only the final step needs any output capture.
func RunManagedStep(ctx context.Context, workspace, command string, captureStdout bool) (ManagedStepResult, error) {
	var output shellOutput
	var stdout io.Writer = io.Discard
	if captureStdout {
		stdout = &output
	}
	code, err := runBash(ctx, workspace, command, stdout, io.Discard, true)
	return ManagedStepResult{ExitCode: code, Stdout: output.buf.String(), StdoutTruncated: output.truncated}, err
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
