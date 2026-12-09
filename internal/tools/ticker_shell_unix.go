//go:build unix

package tools

import (
	"context"
	"time"

	"flashclaw/internal/conversation"
)

func runTickerCommand(parent context.Context, workspace, command string, timeout time.Duration) (conversation.TickerCommandResult, error) {
	result := conversation.TickerCommandResult{StartedAt: time.Now().UTC()}
	if err := parent.Err(); err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	p, err := openGuardedShell(workspace, command, "", nil, ctx.Err)
	if err != nil {
		result.Status = string(conversation.ShellLaunchFailed)
	} else {
		defer p.reapGuard(true)
		done := make(chan shellWaitResult, 1)
		go func() { done <- p.wait() }()
		var waited shellWaitResult
		select {
		case waited = <-done:
		case <-ctx.Done():
			p.stop()
			for _, reader := range p.readers {
				_ = reader.Close()
			}
			waited = <-done
			result.Truncated = true
		}
		result.Status = string(waited.job.State)
		result.Stdout, result.Stderr = waited.job.Stdout, waited.job.Stderr
		result.ExitCode = waited.job.ExitCode
		result.Truncated = result.Truncated || waited.job.Truncated
	}
	if err := parent.Err(); err != nil {
		return result, err
	}
	if ctx.Err() != nil {
		result.Status = "timeout"
		result.ExitCode = nil
	}
	return result, nil
}
