package tools

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"flashclaw/internal/conversation"
)

const (
	maxShellDescriptionChars = 80
	shellHandoffDelay        = 8 * time.Second
	activityShellHandoff     = "shell_handoff"
)

type shellHandoffDelayKey struct{}

// WithShellHandoffDelayForTest shortens the wait in synthetic integration fixtures.
func WithShellHandoffDelayForTest(ctx context.Context, delay time.Duration) context.Context {
	return context.WithValue(ctx, shellHandoffDelayKey{}, delay)
}

type shellResult struct {
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
}

type shellWaitResult struct {
	exitObservedAt time.Time
	job            conversation.ShellJob
	err            error
}

func (r shellWaitResult) syncResult() (any, error) {
	if r.err != nil {
		return nil, r.err
	}
	return shellResult{ExitCode: *r.job.ExitCode, Stdout: r.job.Stdout, Stderr: r.job.Stderr, Truncated: r.job.Truncated}, nil
}

type ShellArgs struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func runShell(ctx context.Context, workspace string, a ShellArgs) (any, error) {
	description, err := a.activityDescription()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reportActivity(ctx, execShellDefinition.Name, description)
	return runShellCommand(ctx, workspace, a.Command)
}

func (a ShellArgs) activityDescription() (string, error) {
	if strings.TrimSpace(a.Command) == "" {
		return "", invalidArgumentsError("command is required")
	}
	description := strings.TrimSpace(a.Description)
	if description == "" || utf8.RuneCountInString(description) > maxShellDescriptionChars ||
		!utf8.ValidString(a.Description) || strings.ContainsFunc(a.Description, invalidActivityRune) {
		return "", invalidArgumentsError("description must be one nonblank line of at most 80 characters without control characters")
	}
	return description, nil
}
