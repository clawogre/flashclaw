package tools

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

const maxShellDescriptionChars = 80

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
	reportActivity(ctx, "run_shell", description)
	return runShellCommand(ctx, workspace, a.Command)
}

func (a ShellArgs) activityDescription() (string, error) {
	if strings.TrimSpace(a.Command) == "" {
		return "", errors.New("command is required")
	}
	description := strings.TrimSpace(a.Description)
	if description == "" || utf8.RuneCountInString(description) > maxShellDescriptionChars ||
		!utf8.ValidString(a.Description) || strings.ContainsFunc(a.Description, invalidActivityRune) {
		return "", errors.New("description must be one nonblank line of at most 80 characters without control characters")
	}
	return description, nil
}
