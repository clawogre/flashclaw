//go:build !unix

package tools

import (
	"context"
	"errors"
	"time"

	"flashclaw/internal/conversation"
)

func runShellCommand(context.Context, string, string) (any, error) {
	return nil, errors.New("shell execution requires Unix")
}

func startGuardedShell(string, string, string, chan<- struct{}, func() error) (backgroundProcess, error) {
	return nil, errors.New("shell execution requires Unix")
}

func runTickerCommand(ctx context.Context, _, _, _ string, _ time.Duration) (conversation.TickerCommandResult, error) {
	return conversation.TickerCommandResult{
		StartedAt: time.Now().UTC(), Status: string(conversation.ShellLaunchFailed),
	}, ctx.Err()
}
